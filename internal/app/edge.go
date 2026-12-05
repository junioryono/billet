package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/netutil"
	"golang.org/x/sync/singleflight"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/mcp"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/oidc"
	"github.com/junioryono/billet/internal/version"
	"github.com/junioryono/billet/internal/webauth"
)

// The edge's server bounds. A browser's or a program's request is small, and an
// edge reachable from the internet holds no connection a silent client chose to
// keep open.
const (
	edgeReadHeaderTimeout = 10 * time.Second
	edgeReadTimeout       = 30 * time.Second
	edgeWriteTimeout      = 60 * time.Second
	edgeIdleTimeout       = 120 * time.Second
	edgeMaxHeaderBytes    = 64 << 10
	edgeMaxConnections    = 1024
	edgeShutdown          = 10 * time.Second
	// edgeTerminalsClose bounds the wait for terminals to close once the edge stops: a
	// close's own five seconds, and as long again for the guest's stream to end.
	edgeTerminalsClose = 10 * time.Second
	maxEdgeSecretBytes = 4096
)

// ServingEdge is the edge a controller serves: its address, or none when the
// configuration names no edge or it could not be served.
type ServingEdge struct {
	addr net.Addr
}

// Addr is where the edge listens, nil when it does not.
func (e *ServingEdge) Addr() net.Addr { return e.addr }

// ServeEdge serves the edge (ADR-035) when server.edge names one: sign-in and the
// API, on a listener of its own, with the loops that end revoked sessions'
// requests and forget old sessions. Only the controller serves it, because a
// session is a ledger write the claim's fence holds.
//
// AN EDGE THAT CANNOT BE SERVED DOES NOT STOP THE CONTROL PLANE, as an alert
// destination whose address cannot be read does not: scheduling matters more than
// sign-in. Its address in use, its certificate or a secret unreadable is logged at
// Error, and nothing listens; `billet check` reports the same before a start.
//
// A WORKSPACE'S PREVIEWS are served on the edge's listener when server.edge.previews
// names their domain, reached through the wire's relay channels (ADR-040).
func (c *Controller) ServeEdge(ctx context.Context, wire *ServingWire) (*ServingEdge, error) {
	if !c.held() {
		return nil, errors.New("app: the edge is served only by the controller")
	}

	cp := c.cp

	// THE RETENTION OF THE EDGE'S ROWS IS THE CONTROLLER'S, before whether an edge
	// is served is asked (#1122): rows an edge wrote, and keys revoked since, are
	// forgotten on schedule even after server.edge is taken away.
	c.loops.Background("edge retention", func(ctx context.Context) {
		retainEdgeRows(ctx, cp.allocator, time.Now, slog.Default())
	})

	if cp.cfg.Server.Edge == nil {
		return &ServingEdge{}, nil
	}

	var plane *nodeplane.Plane
	if wire != nil {
		plane = wire.Plane()
	}

	// NO COUNTER WITHOUT AN ENDPOINT: the edge reads nothing to count with no one to
	// count to. The warning is the edge's either way.
	var observer edge.PreviewObserver
	if cp.cfg.Server.Metrics != nil {
		observer = cp.previewObserver
	}

	served, err := serveEdge(ctx, cp.cfg, cp.allocator, plane, cp.steering, os.Getenv, slog.Default(),
		c.loops.Background, observer)
	if err != nil {
		slog.Error("the edge is not served: sign-in and the API are unavailable until it is fixed and the "+
			"control plane restarted", "error", err)

		return &ServingEdge{}, nil
	}

	return served, nil
}

// serveEdge builds the edge from cfg over the allocator, binds it, and runs it
// and its loops through background until their context ends.
func serveEdge(ctx context.Context, cfg *config.Config, a *alloc.Allocator, plane *nodeplane.Plane,
	steering Steering, getenv func(string) string, log *slog.Logger, background func(string, func(context.Context)),
	observer edge.PreviewObserver,
) (*ServingEdge, error) {
	e := cfg.Server.Edge
	bound := steering.EdgeListener

	opts, served, workspaces, err := edgeOptions(cfg, a, steering, getenv, log)
	if err != nil {
		return nil, err
	}

	// A WORKSPACE IS REACHED ONLY OVER ITS NODE'S RELAY CHANNEL, and what reaches it is
	// bound to the compute it runs on by one binding loop: a terminal always, wherever
	// the node wire is served, and previews where they are configured.
	var bindings *edgePreviews
	attach := &edgeAttach{ops: served.Workspaces(), prover: workspaces.req, computes: a, base: ctx}

	if plane != nil {
		bindings = newEdgePreviews(a, plane, cfg.Server.Workspaces, log)
		// A WORKSPACE SHARED WITH A PERSON IS PREVIEWED ON THE API'S DECISION, the one that
		// answers every other route (#1322).
		bindings.ops = served.Workspaces()
		attach.plane, attach.bindings = plane, bindings
		// WHAT A WORKSPACE'S CHECKOUT HOLDS, read over the same relay (#1039), so a removal
		// without discard is refused or recorded on its guest's word.
		workspaces.checkout = (&checkoutReader{computes: a, plane: plane}).read
		// AND WHAT ITS CODING AGENT IS DOING, over the same relay (#1324), the guest's word; AND ITS
		// OWNER'S START OF IT (#1462), whose accepted start the next read is fresh for.
		agents := newAgentReader(a, plane)
		workspaces.agent = agents.read
		workspaces.agentStart = (&agentStarter{computes: a, plane: plane, forget: agents.forget}).start
	}

	// ATTACH IS SERVED WHETHER OR NOT A NODE WIRE IS: one that is not answers not offered,
	// once the person is known to own the workspace.
	opts.Attach = attach

	cdp := edgeBrowserOptions(&opts, cfg, a, plane, log)

	if e.Previews != nil {
		if plane == nil {
			return nil, errors.New("server.edge.previews: no node wire is served to reach a workspace through")
		}

		opts.Previews = &edge.PreviewOptions{Domain: e.Previews.Domain, Parse: e.ParsePreviewHost,
			Origin: e.PreviewOrigin, Source: bindings, Observer: observer}
	}

	tlsConfig, err := edgeTLS(e)
	if err != nil {
		return nil, err
	}

	// THE EDGE'S OWN LIFE, which its stopping ends before it waits for its terminals: every
	// grant, binding and terminal derives from it, so each terminal is told the edge is
	// stopping rather than outliving the wait.
	life, stop := context.WithCancel(ctx)
	attach.base = life

	if cdp != nil {
		cdp.base = life
	}

	srv, err := edge.New(life, opts)
	if err != nil {
		stop()

		return nil, err
	}

	ln := bound
	if ln == nil {
		var lc net.ListenConfig
		if ln, err = lc.Listen(ctx, "tcp", e.Listen); err != nil {
			stop()

			return nil, fmt.Errorf("server.edge.listen %s: %w", e.Listen, err)
		}
	}

	limited := netutil.LimitListener(ln, edgeMaxConnections)
	if tlsConfig != nil {
		limited = tls.NewListener(limited, tlsConfig)
	}

	httpServer := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: edgeReadHeaderTimeout,
		ReadTimeout: edgeReadTimeout, WriteTimeout: edgeWriteTimeout, IdleTimeout: edgeIdleTimeout,
		MaxHeaderBytes: edgeMaxHeaderBytes, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		BaseContext: func(net.Listener) context.Context { return life }}

	background("edge", func(loop context.Context) {
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			<-loop.Done()

			shut, cancel := context.WithTimeout(context.WithoutCancel(loop), edgeShutdown)
			defer cancel()

			if err := httpServer.Shutdown(shut); err != nil {
				log.Warn("the edge did not drain in time; closing what it still serves", "error", err)
			}

			// THE TERMINALS TOO, which a shutdown does not wait for: the edge's life ends, so
			// each is closed with 1001, and they are waited for within a bound of their own,
			// which a slow request's drain above cannot spend.
			stop()

			closing, cancelClosing := context.WithTimeout(context.WithoutCancel(loop), edgeTerminalsClose)
			defer cancelClosing()

			srv.WaitAttaches(closing)
		}()

		if err := httpServer.Serve(limited); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("the edge stopped serving", "error", err)
		}
		<-stopped
	})
	background("edge session watch", srv.Watch)

	if bindings != nil {
		background("edge workspace bindings", bindings.Run)
	}

	log.Info("serving the edge", "listen", ln.Addr().String(), "origin", e.Origin(), "tls", tlsConfig != nil)

	return &ServingEdge{addr: ln.Addr()}, nil
}

// edgeBrowserOptions gives the edge a browser session's CDP and live view where the API
// serves sessions (#1022): the same session, read again, on its node's relay channel,
// each view paced to the configured budget (#1026). Nil where it serves none.
func edgeBrowserOptions(opts *edge.Options, cfg *config.Config, a *alloc.Allocator, plane *nodeplane.Plane,
	log *slog.Logger,
) *edgeBrowserCDP {
	if cfg.Server.Edge == nil || cfg.Server.Edge.Applications == nil || cfg.Server.Browsers == nil {
		return nil
	}

	cdp := &edgeBrowserCDP{a: a, every: cdpRecheck, now: a.Now, log: log}
	if plane != nil {
		cdp.plane = plane
	}

	opts.Browsers = cdp
	opts.Views = cdp
	opts.ViewBandwidth = int64(cfg.Server.Browsers.EffectiveViewBandwidth())

	return cdp
}

// edgeOptions is the edge's options from the configuration: the served scope,
// the session store over the ledger, the API over the allocator, the sign-in App
// and the issuers, with every secret read from where the configuration names; and
// the API and the workspaces' request side it built, which attach asks too.
func edgeOptions(cfg *config.Config, a *alloc.Allocator, steering Steering, getenv func(string) string,
	log *slog.Logger,
) (edge.Options, *api.API, *edgeWorkspaces, error) {
	e := cfg.Server.Edge
	owners, repos := cfg.ServedScope()
	githubBase := steering.EdgeGitHub

	// A PERSON'S OWN WORKSPACES, through a request side of the edge's own: the edge
	// is served before scheduling, and a request is a ledger write the controller's
	// reconciler carries out (#517).
	workspaces, err := newEdgeWorkspaces(cfg, a, steering.Workspaces)
	if err != nil {
		return edge.Options{}, nil, nil, err
	}

	// AN APPLICATION'S KEYS ONLY WHEN server.edge.applications ASKS FOR THEM (#1025):
	// without it a key is a bearer token nobody vouches for, and the API reads no
	// application.
	var apps api.Applications
	if e.Applications != nil {
		apps = edgeApplications{a: a, now: time.Now}
	}

	// AN APPLICATION'S BROWSER SESSIONS where server.browsers runs them and the edge takes
	// its keys (#1022): a session is an application's, and a person has none.
	var apiOpts []api.Option

	// AN APPLICATION'S EVENTS wherever the edge takes its keys (#1028), whether or not
	// browser sessions still run here: what its sessions and contexts were told is kept.
	if e.Applications != nil {
		apiOpts = append(apiOpts, api.WithEvents(edgeApplications{a: a, now: time.Now}))
	}

	if e.Applications != nil && cfg.Server.Browsers != nil {
		browsers, err := newEdgeBrowsers(cfg.Server.Browsers, a, steering.Browsers)
		if err != nil {
			return edge.Options{}, nil, nil, err
		}

		apiOpts = append(apiOpts, api.WithBrowsers(browsers, e.Origin()))

		// AND ITS BROWSER CONTEXTS where server.browsers.contexts keeps them (#1023), and
		// their keep-alives where those are configured (#1032).
		if cfg.Server.Browsers.Contexts != nil {
			apiOpts = append(apiOpts, api.WithContexts(&edgeContexts{a: a}))

			if cfg.Server.Browsers.Contexts.KeepAlive != nil {
				apiOpts = append(apiOpts, api.WithKeepAlives(&edgeKeepAlives{requests: browsers.requests}))
			}
		}
	}

	// A PERSON'S OWN SCHEDULES (#1321) where workspaces run and an App can prove an owner.
	if schedules := newEdgeSchedules(cfg, a, workspaces.req); schedules != nil {
		apiOpts = append(apiOpts, api.WithSchedules(schedules))
	}

	served, err := api.New(&edgeJobs{a: a, priors: newPriorsCache(a)}, workspaces, newEdgeSecrets(cfg, a), apps,
		time.Now, apiOpts...)
	if err != nil {
		return edge.Options{}, nil, nil, err
	}

	opts := edge.Options{
		Origin: e.Origin(), Secure: e.Secure(), Lifetime: e.Lifetime(), Recheck: e.Recheck(),
		Served: webauth.NewScope(owners, repos), Store: edgeSessions{a: a},
		API: served, Schema: api.Schema, Now: time.Now, Log: log,
	}

	// THE AUTHORISATION SERVER AND MCP ONLY WHEN server.edge.tokens ASKS FOR THEM:
	// their anonymous routes never appear on an edge an upgrade reached.
	if t := e.Tokens; t != nil {
		opts.Tokens = &edge.TokenOptions{Store: edgeTokens{a: a}, RefreshLifetime: t.Lifetime(),
			MCP: mcp.Handler(served.Workspaces(), served.Schedules(), version.Version())}
	}

	if e.Applications != nil {
		opts.Applications = &edge.ApplicationOptions{Store: edgeApplications{a: a, now: time.Now}}
	}

	if g := e.GitHub; g != nil {
		secret, err := edgeSecret("server.edge.github", g.ClientSecretEnv, g.ClientSecretFile, getenv)
		if err != nil {
			return edge.Options{}, nil, nil, err
		}
		opts.GitHub = github.NewUserAuth(g.ClientID, github.ClientSecret(secret))
		if githubBase != "" {
			opts.GitHub = github.NewUserAuthAt(githubBase, githubBase, g.ClientID, github.ClientSecret(secret))
		}
	}

	for i := range e.OIDC {
		o := &e.OIDC[i]
		where := fmt.Sprintf("server.edge.oidc[%d]", i)

		oc := oidc.Config{Issuer: o.Issuer, Audience: o.Audience, ClientID: o.ClientID, RootCAs: steering.EdgeIssuerRoots}
		if o.RequiredClaim != nil {
			oc.ClaimName, oc.ClaimValue = o.RequiredClaim.Name, o.RequiredClaim.Value
		}
		if o.ClientID != "" {
			secret, err := edgeSecret(where, o.ClientSecretEnv, o.ClientSecretFile, getenv)
			if err != nil {
				return edge.Options{}, nil, nil, err
			}
			oc.Secret = oidc.Secret(secret)
		}

		issuer := edge.Issuer{Route: o.Name, Verifier: oidc.New(oc),
			Grant: webauth.NewScope(o.Grant.Owners, o.Grant.Repositories), LinkGitHub: o.LinkGitHub}
		if a := o.Assertion; a != nil {
			issuer.Assertion = &edge.AssertionSource{Header: a.Header, Cookie: a.Cookie}
		}
		opts.Issuers = append(opts.Issuers, issuer)
	}

	return opts, served, workspaces, nil
}

// edgeSecret is a client secret from the environment variable or the file the
// configuration names. NEITHER IS QUOTED WHEN IT FAILS: a variable's name that
// held the secret itself, which the configuration cannot always tell, would be
// the credential.
func edgeSecret(where, env, file string, getenv func(string) string) (string, error) {
	if env != "" {
		v := strings.TrimSpace(getenv(env))
		if v == "" {
			return "", fmt.Errorf("%s: the environment variable client_secret_env names is empty or unset; "+
				"export it in the service's environment", where)
		}

		return v, nil
	}

	v, err := readCredentialFile(file, maxEdgeSecretBytes)
	if err != nil {
		return "", fmt.Errorf("%s.client_secret_file: %w", where, err)
	}

	v = strings.TrimSpace(v)
	if v == "" {
		return "", fmt.Errorf("%s.client_secret_file %s is empty", where, file)
	}

	return v, nil
}

// edgeTLS is the edge's TLS, nil when it serves none: its own certificate, and a
// preview's wildcard certificate for a name under the preview domain, chosen by SNI.
func edgeTLS(e *config.EdgeConfig) (*tls.Config, error) {
	if e.TLS == nil {
		return nil, nil //nolint:nilnil // no TLS is served, which a proxy in front terminates
	}

	cert, err := loadEdgeCertificate("server.edge.tls", e.TLS)
	if err != nil {
		return nil, err
	}

	if e.Previews == nil || e.Previews.TLS == nil {
		return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}, nil
	}

	previewCert, err := loadEdgeCertificate("server.edge.previews.tls", e.Previews.TLS)
	if err != nil {
		return nil, err
	}

	suffix := "." + e.Previews.Domain

	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(hello *tls.ClientHelloInfo,
	) (*tls.Certificate, error) {
		if strings.HasSuffix(strings.ToLower(hello.ServerName), suffix) {
			return &previewCert, nil
		}

		return &cert, nil
	}}, nil
}

// loadEdgeCertificate reads a certificate and key the edge serves, refusing a key file
// readable beyond its owner. where names them in a refusal.
func loadEdgeCertificate(where string, t *config.EdgeTLSConfig) (tls.Certificate, error) {
	key, err := readCredentialFile(t.KeyFile, 1<<20)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%s.key_file: %w", where, err)
	}

	certPEM, err := os.ReadFile(t.CertFile)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%s.cert_file: %w", where, err)
	}

	cert, err := tls.X509KeyPair(certPEM, []byte(key))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%s: the certificate and key are not a pair this control plane can "+
			"serve", where)
	}

	return cert, nil
}

// edgeSessions is the edge's session store over the ledger.
type edgeSessions struct{ a *alloc.Allocator }

func (s edgeSessions) Create(ctx context.Context, n edge.NewSession) error {
	return tooMany(s.a.CreateEdgeSession(ctx, alloc.NewEdgeSession{ID: n.ID, TokenHash: n.TokenHash, CSRFHash: n.CSRFHash,
		Kind: alloc.EdgeSessionKind(n.Kind), Issuer: n.Issuer, Subject: n.Subject, SubjectID: n.SubjectID,
		DisplayName: n.DisplayName, CreatedAt: n.CreatedAt, ExpiresAt: n.ExpiresAt, ByAssertion: n.ByAssertion}))
}

// tooMany is err with the ledger's bound on a person's sessions in the edge's
// words.
func tooMany(err error) error {
	switch {
	case errors.Is(err, alloc.ErrTooManyEdgeSessions):
		return edge.ErrTooManySessions
	case errors.Is(err, alloc.ErrEdgeSessionExpired):
		return edge.ErrSessionExpired
	}

	return err
}

func (s edgeSessions) Read(ctx context.Context, tokenHash string) (edge.Session, error) {
	r, err := s.a.EdgeSession(ctx, tokenHash)
	switch {
	case errors.Is(err, alloc.ErrEdgeSessionNotFound):
		return edge.Session{}, edge.ErrNoSession
	case err != nil:
		return edge.Session{}, err
	}

	return edge.Session{ID: r.ID, CSRFHash: r.CSRFHash, Kind: webauth.Kind(r.Kind), Issuer: r.Issuer,
		Subject: r.Subject, SubjectID: r.SubjectID, DisplayName: r.DisplayName, CreatedAt: r.CreatedAt,
		ExpiresAt: r.ExpiresAt, EndedAt: r.EndedAt,
		Linked: edge.GitHubLink{ID: r.LinkedID, Login: r.LinkedLogin}, ByAssertion: r.ByAssertion,
		LinkVersion: r.LinkVersion}, nil
}

func (s edgeSessions) CreateLinked(ctx context.Context, n edge.NewSession) (edge.GitHubLink, error) {
	link, found, err := s.a.CreateLinkedEdgeSession(ctx, alloc.NewEdgeSession{ID: n.ID, TokenHash: n.TokenHash,
		CSRFHash: n.CSRFHash, Kind: alloc.EdgeSessionKind(n.Kind), Issuer: n.Issuer, Subject: n.Subject,
		SubjectID: n.SubjectID, DisplayName: n.DisplayName, CreatedAt: n.CreatedAt, ExpiresAt: n.ExpiresAt,
		ByAssertion: n.ByAssertion})
	if err != nil || !found {
		return edge.GitHubLink{}, tooMany(err)
	}

	return edge.GitHubLink{ID: link.GitHubID, Login: link.GitHubLogin}, nil
}

func (s edgeSessions) Link(ctx context.Context, l edge.NewLink) (int64, error) {
	n, err := s.a.LinkGitHub(ctx, alloc.NewGitHubLink{Issuer: l.Issuer, Subject: l.Subject, GitHubID: l.GitHub.ID,
		GitHubLogin: l.GitHub.Login, SessionID: l.SessionID, NotAfter: l.NotAfter})
	switch {
	case errors.Is(err, alloc.ErrGitHubLinkedElsewhere):
		return 0, edge.ErrLinkedElsewhere
	case errors.Is(err, alloc.ErrLinkTooLate):
		return 0, edge.ErrLinkTooLate
	case errors.Is(err, alloc.ErrEdgeSessionNotFound):
		return 0, edge.ErrNoSession
	}

	return n, err
}

func (s edgeSessions) Unlink(ctx context.Context, issuer, subject, sessionID string, notAfter time.Time,
	expect int64,
) (bool, int64, error) {
	removed, ended, err := s.a.UnlinkGitHubFrom(ctx, issuer, subject, sessionID, notAfter, expect)
	switch {
	case errors.Is(err, alloc.ErrGitHubLinkChanged):
		return false, 0, edge.ErrLinkChanged
	case errors.Is(err, alloc.ErrEdgeSessionNotFound):
		return false, 0, edge.ErrNoSession
	case errors.Is(err, alloc.ErrLinkTooLate):
		return false, 0, edge.ErrLinkTooLate
	}

	return removed, ended, err
}

func (s edgeSessions) End(ctx context.Context, id, why, by string) (bool, error) {
	return s.a.EndEdgeSession(ctx, id, alloc.EdgeSessionEnd(why), by)
}

func (s edgeSessions) EndedSince(ctx context.Context, since time.Time, afterID string, limit int,
) ([]edge.EndedSession, error) {
	rows, err := s.a.EdgeSessionsEndedSince(ctx, since, afterID, limit)
	if err != nil {
		return nil, err
	}

	out := make([]edge.EndedSession, 0, len(rows))
	for _, r := range rows {
		out = append(out, edge.EndedSession{ID: r.ID, EndedAt: r.EndedAt})
	}

	return out, nil
}

func (s edgeSessions) Standing(ctx context.Context, now time.Time, afterID string, limit int) ([]string, error) {
	return s.a.StandingEdgeSessionIDs(ctx, now, afterID, limit)
}

// edgeJobs is the API's jobs over the allocator, through the one read path
// `billet jobs show --json` reads by.
type edgeJobs struct {
	a      *alloc.Allocator
	priors *priorsCache
}

func (j *edgeJobs) List(ctx context.Context, f alloc.JobFilter, after alloc.JobCursor, limit int,
) ([]alloc.JobSummary, error) {
	return j.a.ListJobs(ctx, f, after, limit)
}

// Record is one job's record as a reader who is not an operator is shown it:
// admitted on its repository before the rest is read, and strict, so a part the
// ledger could not read refuses the request rather than being worded into it.
func (j *edgeJobs) Record(ctx context.Context, lease string, admit func(repo string) bool,
) (jobrecord.Record, error) {
	return jobrecord.Read(ctx, j.a, lease, jobrecord.ReadOptions{Priors: j.priors.at(ctx), Admit: admit,
		Strict: true})
}

// priorsCache is the runtime history a prediction reads, learned once for each
// hour a job started in and kept for the most recent priorsKept of those hours:
// learning reads a window of the ledger, and a browser opening one job after
// another must not read it for each.
type priorsCache struct {
	a     *alloc.Allocator
	group singleflight.Group

	mu    sync.Mutex
	order []time.Time
	held  map[time.Time]*alloc.RuntimePriors
}

// priorsKept is how many hours of history the cache keeps, and priorsBudget how
// long one learn may take.
const (
	priorsKept   = 24
	priorsBudget = 30 * time.Second
)

func newPriorsCache(a *alloc.Allocator) *priorsCache {
	return &priorsCache{a: a, held: map[time.Time]*alloc.RuntimePriors{}}
}

// at is the cache as a jobrecord.Priors for one request.
func (p *priorsCache) at(ctx context.Context) jobrecord.Priors {
	return func(asOf time.Time) (*alloc.RuntimePriors, error) {
		p.mu.Lock()
		if got, ok := p.held[asOf]; ok {
			p.mu.Unlock()

			return got, nil
		}
		p.mu.Unlock()

		// NOT THE FIRST CALLER'S CONTEXT ALONE: the learn is shared, and that caller
		// going away must not fail every other waiting on it. Each caller still
		// waits only as long as its own context lets it.
		shared := p.group.DoChan(asOf.UTC().Format(time.RFC3339), func() (any, error) {
			return p.learn(ctx, asOf)
		})

		var got singleflight.Result
		select {
		case got = <-shared:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
		if got.Err != nil {
			return nil, got.Err
		}

		learned, ok := got.Val.(*alloc.RuntimePriors)
		if !ok {
			return nil, errors.New("app: the runtime priors could not be learned")
		}

		return learned, nil
	}
}

// learn reads the runtime priors as of asOf, bounded on its own, and keeps them.
//
// A PANIC HERE IS RECOVERED HERE: singleflight raises a panic from a read with
// waiters on a goroutine of its own, which nothing recovers.
func (p *priorsCache) learn(ctx context.Context, asOf time.Time) (*alloc.RuntimePriors, error) {
	var learned *alloc.RuntimePriors
	err := errors.New("app: learning the runtime priors panicked")
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("app: learning the runtime priors panicked: %v", r)
			}
		}()

		read, cancel := context.WithTimeout(context.WithoutCancel(ctx), priorsBudget)
		defer cancel()

		learned, err = p.a.RuntimePriorsAsOf(read, asOf)
	}()
	if err != nil {
		return nil, err
	}

	// KEPT BY THE LEARN ITSELF, not by a caller that waited for it: when every
	// caller has gone, the learn is still what the next one wants.
	p.keep(asOf, learned)

	return learned, nil
}

// keep holds what was learned as of asOf, dropping the oldest past priorsKept.
func (p *priorsCache) keep(asOf time.Time, learned *alloc.RuntimePriors) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if _, ok := p.held[asOf]; ok {
		return
	}
	p.held[asOf] = learned
	p.order = append(p.order, asOf)
	if len(p.order) > priorsKept {
		delete(p.held, p.order[0])
		p.order = p.order[1:]
	}
}

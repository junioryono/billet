package e2e

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/application"
	sessions "github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/browserctl"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/workspace"
)

// browserStackOpts are a wire stack whose node runs the simulated backend over host,
// behind gate, with server.browsers configured and server.workspaces not: a deployment
// that runs browser sessions and no workspace.
func browserStackOpts(host *simulated.Host, gate *gatedProvider, extra ...stackOpt) []stackOpt {
	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		p, err := simulated.New(deployment, simulated.OnHost(host), simulated.WithLogger(testLogger(t)))
		if err != nil {
			t.Fatalf("simulated.New: %v", err)
		}

		gate.Provider = p

		return gate
	}

	return append([]stackOpt{
		overTheWire, withBackend(config.ProviderSimulated, build), withLeaseTTL(workspaceTTL),
		withConfigure(func(c *config.Config) {
			c.Server.Browsers = &config.BrowsersConfig{
				GoldenImages: []string{workspaceImage}, MaxVCPU: workspaceVCPU, MaxMemory: workspaceMemory,
			}
		}),
	}, extra...)
}

// chanListener is a net.Listener whose connections are handed to it.
type chanListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newChanListener() *chanListener {
	return &chanListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.closed) })

	return nil
}

func (l *chanListener) Addr() net.Addr { return &net.UnixAddr{Name: "engine", Net: "unix"} }

// hand gives the listener a connection and holds it until whoever accepted it closes
// it, since the simulated host ends a guest's connection when its Serve returns; a
// listener already closed closes it.
func (l *chanListener) hand(c net.Conn) {
	held := &heldConn{Conn: c, done: make(chan struct{})}

	select {
	case l.conns <- held:
	case <-l.closed:
		_ = c.Close()

		return
	}

	select {
	case <-held.done:
	case <-l.closed:
	}
}

// heldConn is a connection whose Close is told to the Serve that handed it over.
type heldConn struct {
	net.Conn

	once sync.Once
	done chan struct{}
}

func (c *heldConn) Close() error {
	c.once.Do(func() { close(c.done) })

	return c.Conn.Close()
}

// sessionEngine is one session's browser engine: the guest's real control protocol
// (guestbrowser.ServeControl) in front of an engine that starts nothing and answers as
// Chrome would, reading the guest's own fields when a start learns them.
type sessionEngine struct {
	mu      sync.Mutex
	report  guestbrowser.Report
	started int
	learned bool
	// pack is what a save of this session packs: its own profile, named for it. restored
	// is the pack its start restored, nil for a fresh one, and identity what it started
	// with.
	pack     []byte
	restored []byte
	identity guestbrowser.Identity
	// saveHold, when set, holds a save's stop until it is closed, and saveEntered is sent to
	// as a save reaches it (holdSave).
	saveHold, saveEntered chan struct{}
}

// holdSave holds this engine's next save until release runs; entered is sent to as it
// arrives.
func (e *sessionEngine) holdSave() (entered <-chan struct{}, release func()) {
	e.mu.Lock()
	defer e.mu.Unlock()

	hold, in := make(chan struct{}), make(chan struct{}, 1)
	e.saveHold, e.saveEntered = hold, in

	return in, sync.OnceFunc(func() { close(hold) })
}

func (e *sessionEngine) Start(_ context.Context, id guestbrowser.Identity, learn bool, pack io.Reader) (
	guestbrowser.Started, error,
) {
	var restored []byte

	if pack != nil {
		var err error
		if restored, err = io.ReadAll(pack); err != nil {
			return guestbrowser.Started{}, err
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	e.started++
	e.learned = learn
	e.restored = restored

	if learn {
		id.Chrome = "158.0.8127.88"
		id.UserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 " +
			"Safari/537.36"
		id.CPUs, id.DeviceMemory = workspaceVCPU, 2
		id.WebGLRenderer = "ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (Subzero) (0x0000C0DE)), SwiftShader " +
			"driver)"
		id.Fonts = "sha256:" + strings.Repeat("ab", 32)
	}

	launch := strings.Repeat("7", 32)
	e.report = guestbrowser.Report{State: guestbrowser.StateRunning, Launch: launch}
	e.identity = id

	return guestbrowser.Started{Product: "Chrome/" + id.Chrome, Launch: launch, Identity: id}, nil
}

func (e *sessionEngine) Stop(_ context.Context, _ string, save bool) (*guestbrowser.Saved, error) {
	e.mu.Lock()
	hold, entered := e.saveHold, e.saveEntered
	e.mu.Unlock()

	if save && hold != nil {
		select {
		case entered <- struct{}{}:
		default:
		}

		<-hold
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	e.report = guestbrowser.Report{State: guestbrowser.StateIdle}

	if save {
		return &guestbrowser.Saved{Size: int64(len(e.pack)), Body: io.NopCloser(bytes.NewReader(e.pack))}, nil
	}

	return nil, nil
}

func (e *sessionEngine) Status() guestbrowser.Report {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.report
}

// Probe answers unknown: no test of the end-to-end suite asks a signed-in probe (#1032), and
// one that did would be told its engine proved nothing.
func (e *sessionEngine) Probe(context.Context, string, guestbrowser.Probe) (guestbrowser.ProbeAnswer, error) {
	return guestbrowser.ProbeAnswer{Result: guestbrowser.ProbeUnknown, Reason: guestbrowser.ProbeNeither}, nil
}

// sessionEngines is every session's engine on the simulated host, made on its first
// connection and served until the test ends.
type sessionEngines struct {
	t       *testing.T
	ctx     context.Context
	mu      sync.Mutex
	engines map[string]*sessionEngine
	ls      map[string]*chanListener
	wg      sync.WaitGroup
}

func newSessionEngines(t *testing.T) *sessionEngines {
	t.Helper()

	// THE ENGINES OUTLIVE THE TEST'S OWN CONTEXT until its cleanup has waited for them.
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	e := &sessionEngines{t: t, ctx: ctx, engines: map[string]*sessionEngine{}, ls: map[string]*chanListener{}}

	t.Cleanup(func() {
		cancel()

		e.mu.Lock()
		for _, l := range e.ls {
			_ = l.Close()
		}
		e.mu.Unlock()

		e.wg.Wait()
	})

	return e
}

// serve is what a session's guest answers on port: its engine's control port, and
// nothing else.
func (e *sessionEngines) serve(session string, port int) simulated.Serve {
	if port != guestbrowser.ControlPort {
		return nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	l, ok := e.ls[session]
	if !ok {
		engine := &sessionEngine{report: guestbrowser.Report{State: guestbrowser.StateIdle},
			pack: []byte("signed in, in session " + session + strings.Repeat(";cookie", 4096))}
		l = newChanListener()
		e.engines[session], e.ls[session] = engine, l

		e.wg.Add(1)

		go func() {
			defer e.wg.Done()

			// A LISTENER CLOSED BY THE CLEANUP is the one way it ends; anything else is said.
			if err := guestbrowser.ServeControl(e.ctx, l, engine, slog.New(slog.DiscardHandler)); err != nil &&
				!errors.Is(err, net.ErrClosed) {
				e.t.Errorf("an engine's control server ended: %v", err)
			}
		}()
	}

	return l.hand
}

func (e *sessionEngines) of(session string) *sessionEngine {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.engines[session]
}

// buildBrowserGolden builds a browser golden and waits until it is published and its
// host's fingerprint for it is known.
func buildBrowserGolden(t *testing.T, s *stack) {
	t.Helper()

	g, err := s.scheduler.Browsers().BuildGolden(t.Context(), workspaceImage, workspaceVCPU, workspaceMemory, "e2e")
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	var got workspace.Golden

	waitUntil(t, "browser golden "+g.ID+" to be published with its host's fingerprint", func() bool {
		got, err = s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		if got.State != workspace.GoldenPublished {
			return false
		}

		known, err := s.alloc.NodeFingerprints(t.Context(), got.Image)
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == got.Evidence.Fingerprint
	})

	if got.Kind != workspace.GoldenBrowser || got.Scope != workspace.BrowserScope(workspaceImage) {
		t.Fatalf("the browser golden was published as kind %q scope %q", got.Kind, got.Scope)
	}
}

func anApplication(t *testing.T, s *stack) alloc.Application {
	t.Helper()

	app, err := s.alloc.CreateApplication(t.Context(), alloc.NewApplication{Name: "e2e-app",
		Owner:    alloc.ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas:   application.Quotas{Contexts: 1, ConcurrentSessions: 2, SessionsPerMinute: 10},
		Ceilings: application.Quotas{Contexts: 10, ConcurrentSessions: 10, SessionsPerMinute: 60},
		By:       "e2e"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	return app
}

func awaitSession(t *testing.T, s *stack, id string, want sessions.State) sessions.Session {
	t.Helper()

	var got sessions.Session

	waitUntil(t, "browser session "+id+" to be "+string(want), func() bool {
		var err error

		got, err = s.alloc.BrowserSession(t.Context(), id)
		if err != nil {
			t.Fatalf("read session: %v", err)
		}

		return got.State == want
	})

	return got
}

// A SESSION IS REFUSED THE DENY LIST ITS CONTROL PLANE IS CONFIGURED WITH (#1469), assembled
// as the CLI assembles it: server.workspaces.network.egress.deny reaches the session's start
// over the wire, and its node asks its backend for a full workspace's egress refusing it.
func TestASessionIsRefusedTheConfiguredDenyList(t *testing.T) {
	host := simulated.NewHost()
	engines := newSessionEngines(t)
	host.ServeBrowsers(engines.serve)

	gate := &gatedProvider{}
	deny := []string{"198.51.100.0/24", "203.0.113.0/24"}

	// ONE CONFIGURE A STACK TAKES, so the browsers block browserStackOpts sets is set again here.
	s := newStack(t, browserStackOpts(host, gate, withConfigure(func(c *config.Config) {
		c.Server.Browsers = &config.BrowsersConfig{
			GoldenImages: []string{workspaceImage}, MaxVCPU: workspaceVCPU, MaxMemory: workspaceMemory,
		}
		c.Server.Workspaces = &config.WorkspacesConfig{
			Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: workspaceAllow}, Deny: deny},
		}
	}))...)
	stop := s.run(t)
	defer stop()

	buildBrowserGolden(t, s)
	app := anApplication(t, s)

	sess, err := s.scheduler.Browsers().Start(t.Context(), browserctl.StartRequest{ApplicationID: app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	sess = awaitSession(t, s, sess.ID, sessions.StateRunning)

	got := gate.launchedEgress(provider.InstanceName(sess.ComputeID))

	want := make([]netip.Prefix, 0, len(deny))
	for _, d := range deny {
		want = append(want, netip.MustParsePrefix(d))
	}

	if !got.IsPublic() || !slices.Equal(got.Deny(), want) {
		t.Errorf("the session's backend was asked for egress %+v, want a full workspace's refusing %v", got, deny)
	}
}

// A BROWSER SESSION RUNS FROM A BROWSER GOLDEN THIS DEPLOYMENT BUILT, OVER THE REAL
// PLANE, WIRE AND NODE, LEARNING THE GUEST'S OWN FIELDS, AND IS CHARGED UNTIL ITS VMM IS
// PROVED GONE (#1022's done-when, the node's half). A deployment that runs no workspace
// runs sessions.
func TestABrowserSessionRunsAndIsChargedUntilItsVMMIsGone(t *testing.T) {
	host := simulated.NewHost()
	engines := newSessionEngines(t)
	host.ServeBrowsers(engines.serve)

	s := newStack(t, browserStackOpts(host, &gatedProvider{})...)
	stop := s.run(t)
	defer stop()

	buildBrowserGolden(t, s)
	app := anApplication(t, s)
	before := usedVCPU(t, s)

	sess, err := s.scheduler.Browsers().Start(t.Context(), browserctl.StartRequest{ApplicationID: app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	sess = awaitSession(t, s, sess.ID, sessions.StateRunning)
	name := provider.InstanceName(sess.ComputeID)

	// THE GUEST'S OWN FIELDS ARE THE GUEST'S, learned, and the rest are what was chosen.
	id, err := guestbrowser.DecodeIdentity([]byte(sess.Identity))
	if err != nil || id.Chrome != "158.0.8127.88" || id.CPUs != workspaceVCPU || id.Timezone != "UTC" {
		t.Errorf("the running session's identity reads %q (%v)", sess.Identity, err)
	}

	if e := engines.of(sess.ID); e == nil {
		t.Error("the session's engine was never reached")
	} else {
		e.mu.Lock()
		started, learned := e.started, e.learned
		e.mu.Unlock()

		if started != 1 || !learned {
			t.Errorf("the session's engine was started %d times, learning %t; want once, learning", started, learned)
		}
	}

	if !listed(t, s.provider, name) {
		t.Fatalf("a running session's VMM %s is not on its host", name)
	}

	if got := usedVCPU(t, s); got != before+workspaceVCPU {
		t.Fatalf("a running session charges %d vCPU, want %d", got-before, workspaceVCPU)
	}

	if err := s.scheduler.Browsers().Release(t.Context(), sess.ID, sessions.ReleaseExplicit,
		"application "+app.ID); err != nil {
		t.Fatalf("Release: %v", err)
	}

	ended := awaitSession(t, s, sess.ID, sessions.StateReleased)

	cmp, err := s.alloc.WorkspaceCompute(t.Context(), ended.ComputeID)
	if err != nil {
		t.Fatalf("read the session's compute: %v", err)
	}

	if cmp.Phase != workspace.PhaseGone || cmp.GoneProof != workspace.ProofTeardownStopped {
		t.Errorf("a released session's compute is %s (%s), want gone on the backend's proof", cmp.Phase,
			cmp.GoneProof)
	}

	if listed(t, s.provider, name) {
		t.Errorf("a released session's VMM %s is still on its host", name)
	}

	if got := usedVCPU(t, s); got != before {
		t.Errorf("after the release the deployment charges %d vCPU, want %d", got, before)
	}
}

// TIME ASKS, AND THE RELEASE IT ASKS ENDS THE SESSION ONLY ON ITS VMM'S PROOF: a session
// left idle past its timeout is released for being idle, its charge held until then.
func TestAnIdleSessionIsReleasedOnlyOnItsVMMsProof(t *testing.T) {
	var (
		mu  sync.Mutex
		now = time.Now()
	)

	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return now
	}

	host := simulated.NewHost()
	engines := newSessionEngines(t)
	host.ServeBrowsers(engines.serve)

	gate := &gatedProvider{}

	s := newStack(t, browserStackOpts(host, gate, withClock(clock))...)
	stop := s.run(t)
	defer stop()

	buildBrowserGolden(t, s)
	app := anApplication(t, s)

	sess, err := s.scheduler.Browsers().Start(t.Context(), browserctl.StartRequest{ApplicationID: app.ID})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	before := usedVCPU(t, s)

	sess = awaitSession(t, s, sess.ID, sessions.StateRunning)

	// THE HOST'S TEARDOWNS HELD, so the release asked is seen before it is proved.
	entered, release := gate.holdDestroys()

	mu.Lock()
	now = now.Add(config.DefaultBrowserIdleTimeout + time.Second)
	mu.Unlock()

	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		release()
		t.Fatal("the idle session's VMM was never asked to stop")
	}

	// ASKED IS NOT ENDED: the charge holds while the teardown is unproved.
	if got := usedVCPU(t, s); got != before {
		t.Errorf("an idle session whose teardown is held charges %d vCPU, want the %d it held", got, before)
	}

	asked, err := s.alloc.BrowserSession(t.Context(), sess.ID)
	if err != nil {
		t.Fatalf("read session: %v", err)
	}

	if asked.Reason != sessions.ReleaseIdleTimeout || asked.State != sessions.StateReleasing {
		t.Errorf("an idle session reads %s for %q while its VMM's teardown is held, want releasing for idle_timeout",
			asked.State, asked.Reason)
	}

	release()

	if got := awaitSession(t, s, sess.ID, sessions.StateReleased); got.Reason != sessions.ReleaseIdleTimeout {
		t.Errorf("the idle session was released for %q", got.Reason)
	}

	if got := usedVCPU(t, s); got != before-workspaceVCPU {
		t.Errorf("after its VMM's proof the deployment charges %d vCPU, want %d", got, before-workspaceVCPU)
	}
}

// A BROWSER GOLDEN, AND SO A SESSION, IS PLACED ONLY AT A SITE ITS CONTROL PLANE OFFERS
// (server.browsers.sites), assembled as the CLI assembles it: a deployment offering sessions at
// aws alone builds no browser golden on a node that names no site, and says which key refused
// it.
func TestASessionIsPlacedOnlyAtASiteItsControlPlaneOffers(t *testing.T) {
	host := simulated.NewHost()
	engines := newSessionEngines(t)
	host.ServeBrowsers(engines.serve)

	// ONE CONFIGURE A STACK TAKES, so the browsers block browserStackOpts sets is set again here.
	s := newStack(t, browserStackOpts(host, &gatedProvider{}, withConfigure(func(c *config.Config) {
		c.Server.Browsers = &config.BrowsersConfig{
			GoldenImages: []string{workspaceImage}, MaxVCPU: workspaceVCPU, MaxMemory: workspaceMemory,
			Sites: []string{"aws"},
		}
		c.Sites = []config.SiteConfig{{Name: "aws", Store: config.SiteStoreCeph}}
	}))...)
	stop := s.run(t)
	defer stop()

	_, err := s.scheduler.Browsers().BuildGolden(t.Context(), workspaceImage, workspaceVCPU, workspaceMemory, "e2e")
	if !errors.Is(err, alloc.ErrNoCapacity) || !strings.Contains(err.Error(), "server.browsers.sites") {
		t.Fatalf("a browser golden on a deployment offering sessions at aws alone, its one node at no site, = %v, "+
			"want no capacity naming server.browsers.sites", err)
	}
}

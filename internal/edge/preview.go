package edge

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/junioryono/billet/internal/oidc"
	"github.com/junioryono/billet/internal/webauth"
)

// A WORKSPACE'S PREVIEWS (ADR-040). Each preview port of each workspace is an origin of
// its own, p<port>-<workspace>.<domain>, on a domain that shares no site with the control
// plane's, so a workspace's code reaches no cookie of the control plane's and no other
// workspace's. A preview is authorised by a session of its own on its own origin, handed
// off from the person's control-plane session by a single-use code and bound to it: the
// parent session ending, narrowing past the workspace's repository, or the workspace
// moving to another compute ends every stream the preview opened.

// Errors a PreviewSource answers a workspace with.
var (
	// ErrNoWorkspace is no workspace of that id.
	ErrNoWorkspace = errors.New("edge: no such workspace")
	// ErrWorkspaceNotRunning is a workspace that runs on no compute now.
	ErrWorkspaceNotRunning = errors.New("edge: the workspace is not running")
)

// PreviewTarget is a workspace as a preview is authorised against it: whose it is, its
// repository, the compute it runs on now, and the ports it lets a preview reach. No
// ports is no preview.
type PreviewTarget struct {
	Workspace  string
	Repository string
	OwnerID    int64
	Compute    string
	Ports      []uint16
	// Person is whom it was authorised for, by GitHub's id, and Basis on what: owner, or
	// the role a share gives them (#1322), viewer or collaborator, which every share
	// lets preview. ShareVia and ShareVersion are the share that gave it, a person's or the
	// writers', and when it was last granted or changed, which the source holds the binding
	// to; ProvedWriter says GitHub said they may write its repository. Empty for a binding
	// that names nobody.
	Person       int64
	Basis        string
	ShareVia     string
	ShareVersion string
	ProvedWriter bool
	// Attach says the binding is a terminal's, held to what a terminal needs; otherwise
	// what a preview needs.
	Attach bool
}

// BasisOwner is the basis a workspace's owner previews it on.
const BasisOwner = "owner"

// ErrUnasked is a share's person whose question was not asked of GitHub, for their
// budget: to a person opening a preview, a preview that does not exist, and to a binding
// already standing could-not-tell, which serves on until its proof is stale.
var ErrUnasked = errors.New("edge: GitHub was not asked about this person just now")

// ErrAccessRevoked is why a binding ended when the share it was opened under no longer
// gives its person what it needs, or could not be read (#1322): the context's cause,
// which a terminal closes as its authorisation ending.
var ErrAccessRevoked = errors.New("edge: the share this was opened under no longer gives it")

// PreviewSource is where a preview's workspace is read and reached: the ledger and the
// node's relay channel, in a deployment.
type PreviewSource interface {
	// Target is the workspace id names as g's person may preview it, its Person and
	// Basis saying how (#1322): ErrNoWorkspace for one they may not, ErrWorkspaceNotRunning,
	// ErrUnasked for a person whose question GitHub was not asked, or any other error for
	// could-not-tell.
	Target(ctx context.Context, workspace string, g *webauth.Grant) (PreviewTarget, error)
	// Retarget is t's workspace as g's person may still preview it on the very grant t was
	// opened on, proved again (#1322): a share's binding authorised again. Its errors are
	// Target's, ErrNoWorkspace for a grant gone or no longer proved.
	Retarget(ctx context.Context, t PreviewTarget, g *webauth.Grant) (PreviewTarget, error)
	// Bind is a context ending with ctx, or once t's compute is no longer the
	// workspace's, it stops running, or that can no longer be read.
	Bind(ctx context.Context, t PreviewTarget) (context.Context, context.CancelFunc)
	// Dial is a connection to port on t's compute; ctx bounds the dial alone.
	Dial(ctx context.Context, t PreviewTarget, port uint16) (net.Conn, error)
	// Used marks t's workspace in use by a preview request, which the source may write
	// at a pace of its own, beyond ctx; it never waits on the ledger.
	Used(ctx context.Context, t PreviewTarget)
}

// PreviewOptions is how the edge serves previews: the domain they are under, how a host
// names one, the origin a preview is served at, and the source of its workspaces.
type PreviewOptions struct {
	Domain string
	Parse  func(host string) (port uint16, workspace string, ok bool)
	Origin func(port uint16, workspace string) string
	Source PreviewSource
	// Observer is told of each breach of the preview contract a request showed
	// (ADR-045); nil counts none.
	Observer PreviewObserver
}

// The preview's bounds.
const (
	// previewCodeLife is how long a hand-off code may be redeemed.
	previewCodeLife = time.Minute
	// previewHeld bounds the codes and preview sessions held at once, which only a
	// signed-in person can make.
	previewHeld = 10000
	// previewStreams bounds the requests one preview session runs at once, and
	// previewStreamsAll every preview's together: a preview's long connections must
	// not take what sign-in and the API are served with.
	previewStreams    = 64
	previewStreamsAll = 512
	// previewIdle is how long a preview session's binding is kept with nothing using it,
	// before its connections are closed and its workspace is no longer watched.
	previewIdle = 5 * time.Minute
	// previewPerParent bounds the hand-off codes, and the preview sessions, one parent
	// session holds at once: one person cannot take what every other's previews need.
	previewPerParent = 32
	// previewDialWait bounds how long a stream to a guest's port may take to open.
	previewDialWait = 30 * time.Second
	// previewBindTries bounds the reads a binding is made from, each raced by another
	// binding, before the request is told to try again.
	previewBindTries = 3
	// previewHeaderBytes bounds the headers a guest answers with, as the edge bounds a
	// request's, and previewHeaderWait how long it may take to begin answering: a guest
	// is not trusted to be small or quick.
	previewHeaderBytes = 64 << 10
	previewHeaderWait  = 5 * time.Minute
	// previewInformational bounds the informational answers a guest sends before its
	// final one, each with headers of its own: the header bound is per answer. The one
	// that reaches it aborts the request.
	previewInformational = 8
	// previewAuthorizing bounds the hand-offs authorised at once, each reading the
	// ledger.
	previewAuthorizing = 64
	// previewSessionPath is where a preview origin redeems its hand-off code.
	previewSessionPath = "/__billet/preview/session"
	// previewShareRecheck is how long a binding opened on a share serves requests before
	// its person is authorised again (#1322): the source's proof through GitHub, which a
	// recent yes answers, so that a share whose person GitHub no longer lets see the
	// repository ends even for a preview whose requests are all short.
	previewShareRecheck = time.Minute
	// previewShareStale is how old a share's binding's proof may grow, its rechecks failing
	// to tell or still under way, before its requests are refused as could-not-tell rather
	// than served; previewRecheckBound bounds one recheck.
	previewShareStale   = 3 * time.Minute
	previewRecheckBound = 30 * time.Second
	// statusUnasked is the status reauthorizePreview answers ErrUnasked with: never written.
	statusUnasked = -1
)

// previewAuthority is the one host a binding's transport knows its connections by; its
// dials ignore it.
const previewAuthority = "workspace.preview.invalid"

// billetTokenPrefixes are how every credential billet mints begins (#517), an
// application's key (#1025) and a browser session's live view token (#1022) included,
// none of which is forwarded to a guest.
var billetTokenPrefixes = []string{webauth.AccessTokenPrefix, webauth.RefreshTokenPrefix, webauth.DeviceCodePrefix,
	webauth.CodePrefix, webauth.ApplicationKeyPrefix, webauth.LiveViewTokenPrefix}

// previewCode is a hand-off from a control-plane session to one preview origin, single
// use, redeemable only by the browser holding the hand-off secret its proof is the hash
// of.
type previewCode struct {
	host       string
	parentHash string
	proof      string
	returnPath string
	expires    time.Time
	sessionEnd time.Time
	// basis is what the hand-off was authorised on, which the session it makes keeps.
	basis string
}

// previewSession is a preview origin's session: the parent session it was handed off
// from, by the hash of its token, which the edge already keeps, and the workspace and
// port its host names. Basis is why the person may reach it: owner, or the role a share
// gives them (#1322), with which they were handed off.
type previewSession struct {
	host       string
	parentHash string
	workspace  string
	port       uint16
	basis      string
	expires    time.Time
	slots      chan struct{}

	mu       sync.Mutex
	binding  *previewBinding
	lastUsed time.Time
	// generation counts the bindings installed: a read made against one generation is
	// installed only if no other was meanwhile.
	generation uint64
	// ended is a session forgotten: nothing binds it again.
	ended bool
}

// previewBinding is a preview session's workspace as it was authorised, and the life of
// what was opened under it: ended when the workspace moves or stops, or the preview
// session ends.
type previewBinding struct {
	target    PreviewTarget
	life      context.Context //nolint:containedctx // the binding's life, which every stream it opened ends with
	cancel    context.CancelFunc
	transport *http.Transport
	// conns is a place for each stream the binding holds open, an upgraded one's
	// included, which the transport stops counting once it hands it over.
	conns chan struct{}
	// breachWarned says a breach of the preview contract was logged for this
	// binding: once a binding, so a front end covering the preview domain is said
	// without a line a request.
	breachWarned atomic.Bool
	// proved is when the binding's person was last authorised, nil once that is taken away:
	// a share's binding is authorised again once it is previewShareRecheck old, by the one
	// request that takes rechecking, the others served meanwhile.
	proved     atomic.Pointer[time.Time]
	rechecking atomic.Bool
}

// sameGrant says t, a share's binding authorised again, stands on the grant b was opened
// on, on the same compute: a share revoked and granted again, the writers share standing
// in for a person's, or a move is another binding. A change of role is the same grant, and
// every share's role lets its person preview.
func (b *previewBinding) sameGrant(t PreviewTarget) bool {
	return t.Basis != "" && t.Basis != BasisOwner && t.Person == b.target.Person && t.Compute == b.target.Compute &&
		t.ShareVia == b.target.ShareVia && t.ShareVersion == b.target.ShareVersion
}

// previews is the edge's preview state, on its own lock.
type previews struct {
	mu          sync.Mutex
	codes       map[string]*previewCode
	sessions    map[string]*previewSession
	slots       chan struct{}
	authorizing chan struct{}
	// inflight is each parent session's hand-offs being authorised now, counted with its
	// codes against previewPerParent.
	inflight map[string]int
	// tickets is the application sign-ins on their way through a provider, by the hash of
	// the ticket each carries as its state; ticketsInflight each parent session's being
	// started now, and ticketsReserved every session's, counted with the tickets against
	// previewPerParent and previewHeld.
	tickets         map[string]*brokerTicket
	ticketsInflight map[string]int
	ticketsReserved int
}

// underPreviewDomain says host is the preview domain or a name under it.
func (s *Server) underPreviewDomain(host string) bool {
	d := s.opts.Previews.Domain
	host = strings.TrimSuffix(host, ".")

	return host == d || strings.HasSuffix(host, "."+d)
}

// routePreview serves a request whose host, or whose connection's SNI, is in the preview
// domain, and answers false for any other, which is the control plane's. THE PREVIEW
// DOMAIN IS RESERVED WHOLE: a name under it that is no preview's, or a connection made
// for a preview carrying another host, is refused here and never reaches the control
// plane's routes.
func (s *Server) routePreview(w http.ResponseWriter, r *http.Request) bool {
	host := hostOf(r)

	var sni string
	if r.TLS != nil {
		sni = strings.ToLower(strings.TrimSuffix(r.TLS.ServerName, "."))
	}

	if !s.underPreviewDomain(host) && (sni == "" || !s.underPreviewDomain(sni)) {
		return false
	}

	noStore(w)

	// EVERY REFUSAL HERE SPENDS THE CODES A REDEMPTION CARRIED, as any attempt does: a
	// document is about to commit at its URL.
	refuse := func(msg string, status int) bool {
		if r.URL.Path == previewSessionPath {
			s.spendCodes(w, r)
		}

		http.Error(w, msg, status)

		return true
	}

	// THE NAME THE CONNECTION WAS OPENED FOR IS THE NAME THE REQUEST IS FOR, in either
	// direction: a request for one preview on a connection made for another, or for the
	// control plane, is refused, not served.
	if r.TLS != nil && sni != host {
		return refuse("this connection was not made for this host", http.StatusMisdirectedRequest)
	}

	// A REQUEST ADDRESSED TO A PREVIEW HOST is counted as it arrives, whatever then
	// answers it; one for the control plane on a connection made for a preview is not.
	s.countBreaches(r.Header)

	port, workspace, ok := s.opts.Previews.Parse(host)
	if !ok {
		return refuse("no such preview", http.StatusNotFound)
	}

	// NO SERVICE WORKER RUNS ON A PREVIEW ORIGIN: one would see every navigation there,
	// a hand-off code in its URL among them, before the edge does. A browser fetches a
	// worker's script, and every update of it, with this header.
	if len(r.Header.Values("Service-Worker")) > 0 {
		return refuse("a preview may not register a service worker", http.StatusForbidden)
	}

	s.handlePreview(w, r, host, port, workspace)

	return true
}

// noStore keeps a response of the edge's own on a preview origin out of every cache.
func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "private, no-store")
}

// handlePreview serves a request whose host is a preview's.
func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request, host string, port uint16, workspace string) {
	// A PREVIEW IS NEVER DRIVEN FROM ANOTHER WORKSPACE'S (previewOriginAllowed), its
	// hand-off and redemption included: a navigation carries no Origin.
	if !s.previewOriginAllowed(r, workspace) {
		// A CODE A REFUSED REDEMPTION CARRIED IS SPENT, as any attempt's is: a document is
		// about to commit at its URL.
		if r.URL.Path == previewSessionPath {
			s.spendCodes(w, r)
		}

		http.Error(w, "a preview is not driven from another origin", http.StatusForbidden)

		return
	}

	if r.URL.Path == previewSessionPath {
		s.redeemPreview(w, r, host)

		return
	}

	ps, ok := s.previewSessionFor(r, host)
	if !ok {
		s.toAuthorize(w, r, host)

		return
	}

	// AN APPLICATION'S SIGN-IN STARTS HERE, the edge's own path, never the guest's.
	if r.URL.Path == brokerStartPath {
		s.brokerStart(w, r, ps, host, port, workspace)

		return
	}

	// THE CAPS ARE TAKEN BEFORE ANYTHING IS READ: a session at its limit asks the ledger
	// nothing more.
	select {
	case ps.slots <- struct{}{}:
		defer func() { <-ps.slots }()
	default:
		http.Error(w, "this preview has as many requests open as it may", http.StatusTooManyRequests)

		return
	}

	select {
	case s.previews.slots <- struct{}{}:
		defer func() { <-s.previews.slots }()
	default:
		http.Error(w, "the control plane serves as many previews as it may", http.StatusServiceUnavailable)

		return
	}

	grant, _, refused := s.sessionByHash(r.Context(), ps.parentHash)
	if refused != nil {
		if refused.status == http.StatusServiceUnavailable {
			http.Error(w, "the preview's session could not be checked just now; try again",
				http.StatusServiceUnavailable)

			return
		}

		s.dropPreview(ps)
		http.SetCookie(w, s.cookies.ClearPreview())
		s.toAuthorize(w, r, host)

		return
	}

	b, status := s.bindPreview(r.Context(), ps, grant, port, workspace)
	if b == nil {
		if status == http.StatusUnauthorized {
			http.SetCookie(w, s.cookies.ClearPreview())
			s.toAuthorize(w, r, host)

			return
		}

		http.Error(w, previewRefusal(status), status)

		return
	}

	// THE REQUEST ENDS WITH ITS GRANT AND ITS BINDING, so a revocation and a move each
	// end what is streaming, a write blocked on the browser included (endWith); every
	// connection it was sent on ends with its binding too (dialPreview).
	ctx, cancel := grant.Bind(r.Context())
	defer cancel()

	stopBinding := context.AfterFunc(b.life, cancel) //nolint:contextcheck // the binding is a second lifetime the request ends with, not its parent
	defer stopBinding()

	// NO PREVIEW IS SERVED UNDER A GRANT ALREADY OVER: Bind ends the request a moment
	// later, and nothing is sent to the guest meanwhile.
	if !grant.Holds() {
		http.Error(w, "the preview's session has ended; open it again", http.StatusUnauthorized)

		return
	}

	// AN OPEN STREAM IS AUTHORISED AGAIN AS THE PARENT IS RECHECKED: a person who can no
	// longer see the repository loses a WebSocket they opened before, without a second
	// request.
	go s.recheckWhileOpen(ctx, cancel, ps, b, port)

	s.opts.Previews.Source.Used(r.Context(), b.target)

	// A PREVIEW'S RESPONSE MAY BE LONG, a WebSocket longer: the edge's read and write
	// bounds are for its own small requests, and are lifted here. What ends it is its
	// authorisation, its binding or the person; pw interrupts a blocked write then, armed
	// only after the lift, so the lift never undoes it.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})  //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift
	_ = rc.SetWriteDeadline(time.Time{}) //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift

	pw := &previewWriter{ResponseWriter: w, life: ctx}
	stop := pw.endWith(ctx)
	defer stop()

	// THE GUEST'S ANSWER CARRIES ITS OWN, made private (modifyPreviewResponse).
	w.Header().Del("Cache-Control")

	s.previewProxy(b).ServeHTTP(pw, r.WithContext(ctx)) //nolint:contextcheck // ctx reaches the rewrite in the request it is handed, through the proxy
}

// previewOriginAllowed says the request may be served by its Origin: none, or a preview of
// the same workspace, whose owner and guest are this preview's. Any other origin is
// refused, an opaque one included: a host beside the preview domain on its registrable
// domain is same-site and carries the preview cookie, and so is another workspace's
// preview when the domain is off the Public Suffix List, and nothing else sends an
// Origin with a preview's cookie.
func (s *Server) previewOriginAllowed(r *http.Request, workspace string) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}

	if len(origins) != 1 {
		return false
	}

	u, err := url.Parse(origins[0])
	if err != nil || u.Hostname() == "" {
		return false
	}

	port, ws, ok := s.opts.Previews.Parse(strings.ToLower(u.Hostname()))

	return ok && ws == workspace && strings.EqualFold(origins[0], s.opts.Previews.Origin(port, ws))
}

// recheckWhileOpen asks about the parent session every recheck interval while a request
// is open, and ends it when the session ends, narrows past the preview, or cannot be told.
func (s *Server) recheckWhileOpen(ctx context.Context, cancel context.CancelFunc, ps *previewSession,
	b *previewBinding, port uint16,
) {
	// A SHARE'S STREAM IS ASKED ABOUT AS OFTEN AS ITS BINDING'S REQUESTS ARE, so an open
	// one lasts no longer past GitHub's no than a short one does.
	every := s.opts.Recheck
	if b.target.Basis != BasisOwner {
		every = min(every, previewShareRecheck)
	}

	tick := time.NewTicker(every)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}

		// COULD-NOT-TELL ENDS THE STREAM TOO, as it refuses a new request: the parent
		// session is kept, and the person reconnects once it can be told. A share's stream
		// reads it within the recheck's bound, so a read that stalls ends the stream rather
		// than holding it past its proof's.
		read, readDone := ctx, context.CancelFunc(func() {})
		if b.target.Basis != BasisOwner {
			read, readDone = context.WithTimeout(ctx, previewRecheckBound)
		}

		g, _, refused := s.sessionByHash(read, ps.parentHash)
		readDone()

		if refused != nil || !s.mayPreview(g, b.target, port) {
			cancel()

			return
		}

		// A SHARE IS PROVED AGAIN, through GitHub, as a new request's binding would be: a
		// person who can no longer see the repository loses what the share opened.
		// NOT ASKED FOR ITS BUDGET is could-not-tell, which ends the stream only once its
		// binding's proof is stale.
		if b.target.Basis != BasisOwner {
			switch status := s.reauthorizePreview(ctx, g, port, b); {
			case status == http.StatusOK:
				// A stream with no request beside it keeps its binding proved by its own
				// rechecks, so a budget short later counts from the last one that answered.
				ps.refreshed(b, s.opts.Now())
			case status == statusUnasked &&
				proofAge(s.opts.Now(), b) < previewShareStale:
			case status == statusUnasked:
				cancel()

				return
			case status == http.StatusServiceUnavailable:
				// COULD NOT TELL: nothing serves on the last proof until a recheck answers.
				b.proved.Store(nil)
				cancel()

				return
			default:
				// A GRANT GONE, OR A WORKSPACE MOVED, ends everything the binding opened, not
				// only this stream: no other request on it serves from what GitHub refused.
				ps.dropBinding(b)
				cancel()

				return
			}
		}
	}
}

// toAuthorize sends a browser's navigation to the control plane's origin to be handed a
// preview session, and refuses anything else: only a navigation can follow a redirect
// back. The browser is given a hand-off secret on this host first, which the code it will
// be handed is bound to.
func (s *Server) toAuthorize(w http.ResponseWriter, r *http.Request, host string) {
	// A NAVIGATION ALONE BEGINS A HAND-OFF: a page's images and scripts, which a browser
	// marks as no navigation, are refused rather than each given a hand-off of its own.
	if !topLevelNavigation(r) {
		http.Error(w, "sign in to this preview first", http.StatusUnauthorized)

		return
	}

	secret, err := webauth.NewSecret()
	if err != nil {
		http.Error(w, "a preview could not be opened just now", http.StatusServiceUnavailable)

		return
	}

	http.SetCookie(w, s.cookies.Handoff(secret))

	q := url.Values{"host": {host}, "proof": {secret.Hash()}, "return": {returnPath(r.URL.RequestURI())}}
	http.Redirect(w, r, s.opts.Origin+"/previews/authorize?"+q.Encode(), http.StatusSeeOther)
}

// topLevelNavigation says r is a browser's navigation of a window: a GET or HEAD that a
// browser marks, when it marks it at all, as a navigation to a document, never a
// subresource or a frame's.
func topLevelNavigation(r *http.Request) bool {
	mode, dest := r.Header.Get("Sec-Fetch-Mode"), r.Header.Get("Sec-Fetch-Dest")

	return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		(mode == "" || mode == "navigate") && (dest == "" || dest == "document")
}

// previewAuthorize hands a signed-in person's session off to one preview origin, on the
// control plane's own origin: only the person's session cookie authorises it, never a
// bearer token, which a browser following a redirect does not carry.
func (s *Server) previewAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	host := strings.ToLower(q.Get("host"))
	proof := q.Get("proof")

	port, workspace, ok := s.opts.Previews.Parse(host)
	if !ok || !hashShaped(proof) {
		http.Error(w, "that is not a preview's hand-off", http.StatusBadRequest)

		return
	}

	// MINTED ONLY FOR A TOP-LEVEL NAVIGATION from no other origin, refused before anything
	// is read: a page elsewhere that sends the person's cookie here, a subresource, and a
	// frame, whose document a preview could read once the hand-off commits one, are not.
	if !s.previewOriginAllowed(r, workspace) || !topLevelNavigation(r) {
		http.Error(w, "a preview is opened by a navigation of its own", http.StatusForbidden)

		return
	}

	if len(r.Header.Values("Authorization")) > 0 {
		http.Error(w, "a preview is opened from a signed-in session, not a bearer token", http.StatusUnauthorized)

		return
	}

	token, ok := s.cookies.SessionToken(r)
	if !ok {
		s.toSignIn(w, r)

		return
	}

	// BOUNDED BEFORE ANYTHING IS READ: in all, and for this session's hand-offs.
	select {
	case s.previews.authorizing <- struct{}{}:
		defer func() { <-s.previews.authorizing }()
	default:
		http.Error(w, "the control plane is opening as many previews as it may", http.StatusServiceUnavailable)

		return
	}

	parent := token.Hash()
	if !s.reserveHandOff(parent) {
		http.Error(w, "this session holds as many preview hand-offs as it may", http.StatusServiceUnavailable)

		return
	}

	// THE RESERVATION BECOMES THE CODE (publishHandOff), or is given back.
	published := false
	defer func() {
		if !published {
			s.releaseHandOff(parent)
		}
	}()

	grant, _, _, refused := s.session(r, token)
	switch {
	case refused == refuseNoSession || refused == refuseSignInAgain:
		s.toSignIn(w, r)

		return
	case refused != nil:
		refused.write(w, s.cookies)

		return
	}

	target, status := s.authorizePreview(r.Context(), grant, port, workspace)
	if status != http.StatusOK {
		http.Error(w, previewRefusal(status), status)

		return
	}

	code, err := webauth.NewSecret()
	if err != nil {
		http.Error(w, "a preview could not be opened just now", http.StatusServiceUnavailable)

		return
	}

	now := s.opts.Now()
	published = true

	if !s.publishHandOff(code.Hash(), &previewCode{host: host, parentHash: token.Hash(), proof: proof,
		returnPath: returnPath(q.Get("return")), expires: now.Add(previewCodeLife), sessionEnd: grant.ExpiresAt,
		basis: target.Basis}) {
		http.Error(w, "the control plane holds as many preview hand-offs as it may", http.StatusServiceUnavailable)

		return
	}

	http.Redirect(w, r, s.opts.Previews.Origin(port, workspace)+previewSessionPath+"?code="+
		url.QueryEscape(code.Reveal()), http.StatusSeeOther)
}

// hashShaped says v is a secret's hash as Secret.Hash writes it: 64 lowercase hex digits.
func hashShaped(v string) bool {
	if len(v) != 64 {
		return false
	}

	for _, c := range v {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// toSignIn sends a person to sign in with GitHub and back to this request; a preview is
// reached only by its owner, by their GitHub id, so GitHub is where a person with no
// session signs in (one signed in through an issuer and linked brings their session).
func (s *Server) toSignIn(w http.ResponseWriter, r *http.Request) {
	if s.opts.GitHub == nil {
		http.Error(w, "a preview is opened by its owner signed in with GitHub, which this control plane does not "+
			"offer", http.StatusUnauthorized)

		return
	}

	http.Redirect(w, r, "/auth/github/start?"+url.Values{"return": {r.URL.RequestURI()}}.Encode(),
		http.StatusSeeOther)
}

// redeemPreview turns a hand-off code into a preview session on the host it was minted
// for, once, for the browser holding the hand-off secret the code is bound to: a code
// seen by a guest's script or service worker redeems nothing elsewhere.
func (s *Server) redeemPreview(w http.ResponseWriter, r *http.Request, host string) {
	// EVERY CODE THE URL CARRIES IS SPENT before it is judged, so none outlives a refusal;
	// one code alone, in a query that reads whole, is redeemed.
	codes := s.spendCodes(w, r)
	if _, err := url.ParseQuery(r.URL.RawQuery); err != nil || len(codes) != 1 || codes[0].raw == "" {
		http.Error(w, "no hand-off code", http.StatusBadRequest)

		return
	}

	code, ok := codes[0].held, codes[0].held != nil

	now := s.opts.Now()

	var (
		secret webauth.Secret
		held   bool
	)

	if ok {
		// THIS HAND-OFF'S COOKIE ALONE is read: another tab's is left.
		secret, held = s.cookies.HandoffSecret(r, code.proof)
	}

	switch {
	case !ok:
		http.Error(w, "that hand-off code is not one this control plane gave, or was used", http.StatusForbidden)

		return
	case !now.Before(code.expires):
		http.Error(w, "that hand-off code has expired; open the preview again", http.StatusForbidden)

		return
	case code.host != host:
		http.Error(w, "that hand-off code is for another preview", http.StatusForbidden)

		return
	case !held || secret.Hash() != code.proof:
		http.Error(w, "this browser did not ask for that hand-off; open the preview again", http.StatusForbidden)

		return
	}

	token, err := webauth.NewSecret()
	if err != nil {
		http.Error(w, "a preview could not be opened just now", http.StatusServiceUnavailable)

		return
	}

	port, workspace, _ := s.opts.Previews.Parse(host)
	ps := &previewSession{host: host, parentHash: code.parentHash, workspace: workspace, port: port,
		basis: code.basis, expires: code.sessionEnd, slots: make(chan struct{}, previewStreams), lastUsed: now}

	if !s.holdPreview(token.Hash(), ps) {
		http.Error(w, "the control plane holds as many previews as it may", http.StatusServiceUnavailable)

		return
	}

	http.SetCookie(w, s.cookies.Preview(token, code.sessionEnd))
	http.Redirect(w, r, code.returnPath, http.StatusSeeOther)
}

// authorizePreview is the workspace a grant may preview port of, and http.StatusOK, or
// the status a refusal answers with: a workspace the grant may not preview is one that
// does not exist.
func (s *Server) authorizePreview(ctx context.Context, g *webauth.Grant, port uint16, workspace string,
) (PreviewTarget, int) {
	t, err := s.opts.Previews.Source.Target(ctx, workspace, g)

	switch {
	// A PERSON GITHUB WAS NOT ASKED ABOUT opens nothing, and learns nothing of the
	// workspace: as one that does not exist.
	case errors.Is(err, ErrNoWorkspace), errors.Is(err, ErrUnasked):
		return PreviewTarget{}, http.StatusNotFound
	case err != nil && !errors.Is(err, ErrWorkspaceNotRunning):
		s.opts.Log.Warn("a preview's workspace could not be read", "workspace", workspace, "error", err)

		return PreviewTarget{}, http.StatusServiceUnavailable
	case !s.mayPreview(g, t, port):
		return PreviewTarget{}, http.StatusNotFound
	case errors.Is(err, ErrWorkspaceNotRunning):
		return PreviewTarget{}, http.StatusConflict
	}

	return t, http.StatusOK
}

// reauthorizePreview says g may still preview port of b's workspace on the grant b was
// opened on, http.StatusOK, or the status a refusal answers with, statusUnasked for a
// question GitHub was not asked; within previewRecheckBound.
func (s *Server) reauthorizePreview(ctx context.Context, g *webauth.Grant, port uint16, b *previewBinding) int {
	ctx, cancel := context.WithTimeout(ctx, previewRecheckBound)
	defer cancel()

	t, err := s.opts.Previews.Source.Retarget(ctx, b.target, g)

	switch {
	case errors.Is(err, ErrUnasked):
		return statusUnasked
	case errors.Is(err, ErrNoWorkspace):
		return http.StatusNotFound
	case err != nil && !errors.Is(err, ErrWorkspaceNotRunning):
		s.opts.Log.Warn("a preview's workspace could not be read", "workspace", b.target.Workspace, "error", err)

		return http.StatusServiceUnavailable
	case !s.mayPreview(g, t, port) || !b.sameGrant(t):
		return http.StatusNotFound
	case errors.Is(err, ErrWorkspaceNotRunning):
		return http.StatusConflict
	}

	return http.StatusOK
}

// mayPreview says g may reach port of t: its owner, by GitHub's numeric id (a GitHub
// sign-in's, or the GitHub account an issuer's subject linked), or the person a share
// gives it to (#1322), whom the source proved through GitHub, while the grant still sees
// the workspace's repository, on a port the workspace lets a preview reach. Nothing is a
// yes by default: no owner, no id, no basis, no repository or no ports refuse.
//
// NEVER A SESSION HELD TO A PROXY'S ASSERTION (#1077): a preview's own requests reach the
// preview's origin, which the proxy's token is not sent to, so its parent session is read
// without the assertion it is held to (sessionByHash). A session of an issuer that holds
// its sessions to an assertion, or of one this edge no longer serves, previews nothing.
func (s *Server) mayPreview(g *webauth.Grant, t PreviewTarget, port uint16) bool {
	p := g.Principal

	if p.Kind == webauth.KindOIDC {
		issuer, ok := s.issuerNamed(p.Issuer)
		if !ok || issuer.Assertion != nil {
			return false
		}
	}

	id, ok := p.GitHubID()

	var person bool

	switch t.Basis {
	case BasisOwner:
		person = t.OwnerID != 0 && id == t.OwnerID
	case "":
	default:
		person = t.Person > 0 && id == t.Person && id != t.OwnerID
	}

	return ok && person && t.Repository != "" && g.Scope().Sees(t.Repository) && slices.Contains(t.Ports, port)
}

// previewRefusal is the words a refused preview is answered with, which quote nothing.
func previewRefusal(status int) string {
	switch status {
	case http.StatusNotFound:
		return "no such preview"
	case http.StatusConflict:
		return "the workspace is not running"
	default:
		return "the preview could not be checked just now; try again"
	}
}

// bindPreview is ps's binding to its workspace, made again when the last one ended:
// authorised again for the grant, and ending when the workspace moves or stops. Nil and
// the status a refusal answers with when it cannot be; http.StatusUnauthorized for a
// preview session that has ended.
func (s *Server) bindPreview(ctx context.Context, ps *previewSession, g *webauth.Grant, port uint16,
	workspace string,
) (*previewBinding, int) {
	b, status := s.bindPreviewTries(ctx, ps, g, port, workspace)

	// A SESSION THAT ENDED is said, whatever its last read refused, as its next request would
	// be told: its cookie is cleared and the person signs in again.
	if status != http.StatusOK && ps.hasEnded() {
		return nil, http.StatusUnauthorized
	}

	return b, status
}

// bindPreviewTries is bindPreview's reads, before the session is asked whether it ended.
func (s *Server) bindPreviewTries(ctx context.Context, ps *previewSession, g *webauth.Grant, port uint16,
	workspace string,
) (*previewBinding, int) {
	// THE WORKSPACE IS READ OUTSIDE THE SESSION'S LOCK, so a slow ledger holds no reaper and
	// no other request of the session; what was read is installed only if the session
	// still stands and no other binding was installed meanwhile, which may since have
	// been ended by a move: a read that raced one is made again, never installed stale.
	for range previewBindTries {
		b, status, done, generation := ps.current(g, port, s.opts.Now(), s.mayPreview)
		if done && b != nil && b.target.Basis != BasisOwner {
			if b, status, again := s.recheckShare(ctx, ps, g, port, b); !again {
				return b, status
			}

			continue
		}

		if done {
			return b, status
		}

		t, status := s.authorizePreview(ctx, g, port, workspace)
		if status != http.StatusOK {
			return nil, status
		}

		if b, status, installed := s.install(ps, t, port, generation); installed {
			return b, status
		}
	}

	return nil, http.StatusServiceUnavailable
}

// hasEnded says ps ended.
func (ps *previewSession) hasEnded() bool {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	return ps.ended
}

// install makes ps's binding to t, the workspace as read when ps's bindings had reached
// generation, and false when another was installed since, so t may be stale.
func (s *Server) install(ps *previewSession, t PreviewTarget, port uint16, generation uint64,
) (*previewBinding, int, bool) {
	// THE BINDING REPLACED IS CLOSED ONCE THE LOCK IS LET GO: its connections' closes may
	// wait, and no other request of the session, or the reaper, waits with them.
	var replaced *previewBinding
	defer func() { replaced.closeOutside() }()

	ps.mu.Lock()
	defer ps.mu.Unlock()

	switch {
	case ps.ended:
		return nil, http.StatusUnauthorized, true
	case ps.generation != generation:
		return nil, 0, false
	case ps.binding != nil:
		replaced = ps.binding
		ps.binding = nil
	}

	// THE BINDING LIVES AS LONG AS THE EDGE, not the request that made it, and watches the
	// one port its preview serves: another port leaving the workspace's list ends nothing.
	bound := t
	bound.Ports = []uint16{port}
	life, cancel := s.opts.Previews.Source.Bind(s.base, bound)

	b := &previewBinding{target: t, life: life, cancel: cancel, conns: make(chan struct{}, previewStreams)}
	installed := s.opts.Now()
	b.proved.Store(&installed)
	b.transport = &http.Transport{
		DialContext: func(dial context.Context, _, _ string) (net.Conn, error) {
			return s.dialPreview(dial, b, port)
		},
		DisableCompression:     true,
		MaxIdleConns:           previewStreams,
		MaxIdleConnsPerHost:    previewStreams,
		IdleConnTimeout:        90 * time.Second,
		MaxResponseHeaderBytes: previewHeaderBytes,
		ResponseHeaderTimeout:  previewHeaderWait,
	}
	ps.binding = b
	ps.generation++

	return b, http.StatusOK, true
}

// recheckShare is a share's binding b, served while its proof is younger than
// previewShareRecheck, authorised again by the one request that takes it once it is
// older, and refused as could-not-tell once it is previewShareStale without a recheck
// that answered. again says b ended or was replaced meanwhile, and the request binds anew.
func (s *Server) recheckShare(ctx context.Context, ps *previewSession, g *webauth.Grant, port uint16,
	b *previewBinding,
) (*previewBinding, int, bool) {
	age := proofAge(s.opts.Now(), b)

	switch {
	case age < previewShareRecheck:
		return b, http.StatusOK, false
	case !b.rechecking.CompareAndSwap(false, true):
		// ANOTHER REQUEST RECHECKS IT: served meanwhile, unless no recheck has answered
		// for longer than any should take.
		switch serve, again := ps.serves(b, s.opts.Now()); {
		case again:
			return nil, 0, true
		case !serve:
			return nil, http.StatusServiceUnavailable, false
		}

		return b, http.StatusOK, false
	}

	// THE FLAG IS LET GO ON EVERY PATH, a panic's included.
	defer b.rechecking.Store(false)

	status := s.reauthorizePreview(ctx, g, port, b)

	switch {
	case status == http.StatusOK && ps.refreshed(b, s.opts.Now()):
		return b, http.StatusOK, false
	case status == http.StatusOK:
		// ENDED OR REPLACED MEANWHILE: bound again, or the session's end said.
		return nil, 0, true
	case status == statusUnasked:
		// NOT ASKED, NOT REFUSED: served while GitHub said yes lately, and asked again next
		// time; a binding that is no longer the session's binds anew.
		switch serve, again := ps.serves(b, s.opts.Now()); {
		case again:
			return nil, 0, true
		case serve:
			return b, http.StatusOK, false
		}

		return nil, http.StatusServiceUnavailable, false
	case status == http.StatusServiceUnavailable:
		// A RECHECK THAT COULD NOT TELL leaves nothing to serve on: until one answers, no
		// request takes the last proof as standing.
		b.proved.Store(nil)

		return nil, http.StatusServiceUnavailable, false
	}

	ps.dropBinding(b)

	// THE GRANT IS GONE: the request binds anew, on whatever grant now gives the person
	// the preview, if any does; a workspace that stopped says so.
	if status == http.StatusNotFound {
		return nil, 0, true
	}

	return nil, status, false
}

// serves says b may be served on its last proof at now: it is still ps's live binding, ps
// stands, and the proof is younger than previewShareStale. again says b is no longer ps's
// live binding (dropped by a stream's refusal, replaced, or ended) or ps ended, so the
// request authorises again, binding anew or told the session ended, rather than being
// served on grace or refused as could-not-tell.
func (ps *previewSession) serves(b *previewBinding, now time.Time) (bool, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	// NO LONGER THE SESSION'S LIVE BINDING, or the session ended: the request authorises
	// again, which binds anew or says the session's end.
	if ps.ended || ps.binding != b || b.life.Err() != nil {
		return false, true
	}

	return proofAge(now, b) < previewShareStale, false
}

// proofAge is how long ago b's proof was, at now: the older of the monotonic clock's age,
// which a wall clock stepped back cannot make young, and the wall clock's, which counts a
// host's sleep the monotonic clock does not (a wall clock stepped back alone leaves the
// monotonic age). A clock reading before the proof, or a proof taken away, is as old as a
// proof can be, never younger than none.
func proofAge(now time.Time, b *previewBinding) time.Duration {
	proved := b.proved.Load()
	if proved == nil {
		return math.MaxInt64
	}

	age, wall := now.Sub(*proved), now.Round(0).Sub(proved.Round(0))
	if age < 0 {
		return math.MaxInt64
	}

	return max(age, wall)
}

// refreshed marks b authorised again at now, and answers true, only while b is still ps's
// live binding and ps stands; it lets the next request recheck either way.
func (ps *previewSession) refreshed(b *previewBinding, now time.Time) bool {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	if ps.ended || ps.binding != b || b.life.Err() != nil {
		return false
	}

	b.proved.Store(&now)

	return true
}

// dropBinding ends b, when it is still ps's binding, and everything it opened: the next
// request authorises and binds again.
func (ps *previewSession) dropBinding(b *previewBinding) {
	ps.mu.Lock()

	if ps.binding == b {
		ps.binding = nil
	}

	ps.mu.Unlock()

	b.closeOutside()
}

// current is the session's live binding, judged for g on port, and true; or false and
// the generation its bindings have reached, when there is none and one must be made. An
// ended session answers http.StatusUnauthorized.
func (ps *previewSession) current(g *webauth.Grant, port uint16, now time.Time,
	may func(*webauth.Grant, PreviewTarget, uint16) bool,
) (*previewBinding, int, bool, uint64) {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	if ps.ended {
		return nil, http.StatusUnauthorized, true, 0
	}

	ps.lastUsed = now

	b := ps.binding
	if b == nil || b.life.Err() != nil {
		return nil, 0, false, ps.generation
	}

	// THE GRANT IS JUDGED AT EVERY REQUEST, the binding only when it ends: a narrowed
	// scope or another person's session refuses at once.
	if !may(g, b.target, port) {
		return nil, http.StatusNotFound, true, 0
	}

	return b, http.StatusOK, true, 0
}

// dialPreview opens a stream to the binding's workspace port. The open ends with the
// request that asked for it or the binding, whichever is first; the connection, once
// open, ends with the binding alone, so one the transport pools is never reused past it.
func (s *Server) dialPreview(dial context.Context, b *previewBinding, port uint16) (net.Conn, error) {
	// BOUNDED: a relay open waits for its answer as long as its context lives, and the
	// transport's dial context outlives the request that asked.
	open, cancel := context.WithTimeout(dial, previewDialWait)
	defer cancel()

	stopOpen := context.AfterFunc(b.life, cancel) //nolint:contextcheck // the binding is a second lifetime the open ends with, not its parent
	defer stopOpen()

	// A PLACE BEFORE THE DIAL, given back when the connection closes, so a binding holds
	// at most previewStreams streams however the transport counts them. NEVER WAITED FOR:
	// the transport dials apart from the request, so a dial waiting here would outlive it.
	select {
	case b.conns <- struct{}{}:
	default:
		return nil, errors.New("edge: the preview holds as many streams as it may")
	}

	conn, err := s.opts.Previews.Source.Dial(open, b.target, port)
	if err != nil {
		<-b.conns

		return nil, err
	}

	bc := &boundConn{Conn: conn, release: func() { <-b.conns }}
	bc.stop = context.AfterFunc(b.life, func() { _ = bc.end() }) //nolint:contextcheck,errcheck // a pooled connection ends with its binding, never a request; whoever holds it sees the close's error

	return bc, nil
}

// boundConn is a connection closed when the binding it was opened under ends, and its
// binding's place given back once, only after it is closed: by the binding's end or by
// whoever holds it, whichever is first.
type boundConn struct {
	net.Conn

	stop    func() bool
	release func()
	once    sync.Once
	err     error
}

func (c *boundConn) Close() error {
	c.stop()

	return c.end()
}

// end closes the connection and then gives back its place, once.
func (c *boundConn) end() error {
	c.once.Do(func() {
		c.err = c.Conn.Close()
		c.release()
	})

	return c.err
}

// CloseWrite passes a half-close on to the guest, which may still answer.
func (c *boundConn) CloseWrite() error {
	if h, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return h.CloseWrite()
	}

	return errors.ErrUnsupported
}

// close ends the binding and everything it opened.
func (b *previewBinding) close() {
	b.cancel()
	b.transport.CloseIdleConnections()
}

// closeOutside closes b, if there is one, where no session's lock is held.
func (b *previewBinding) closeOutside() {
	if b != nil {
		b.close()
	}
}

// previewWriter is what a preview's response is written through: every header it writes,
// an informational one's included, carries none of billet's cookies, and a connection a
// WebSocket hijacks closes when the request's life ends.
type previewWriter struct {
	http.ResponseWriter

	life context.Context //nolint:containedctx // the request's life, which a hijacked connection ends with
}

func (w *previewWriter) WriteHeader(code int) {
	webauth.FilterSetCookies(w.Header())

	// AN INFORMATIONAL ANSWER'S HEADERS TOO, which the proxy copies here unfiltered.
	for _, name := range previewCacheHeaders {
		w.Header().Del(name)
	}

	if code >= 100 && code < 200 {
		w.Header().Del("Cache-Control")
	}

	w.ResponseWriter.WriteHeader(code)
}

func (w *previewWriter) Write(p []byte) (int, error) {
	webauth.FilterSetCookies(w.Header())

	return w.ResponseWriter.Write(p)
}

// Hijack is the connection, closed when the request's life ends: a WebSocket's copy to a
// browser that stopped reading is interrupted by its revocation. endWith's deadline
// reaches a hijacked connection too in today's net/http, which no contract promises, so
// the close is made here as well.
func (w *previewWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}

	context.AfterFunc(w.life, func() { _ = conn.Close() })

	return conn, rw, nil
}

// Unwrap is the writer under it, for a ResponseController.
func (w *previewWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// endWith interrupts a write or read to the browser blocked when ctx ends, and answers
// what stops that: once it returns, the interruption has either not begun and never will,
// or is over, so it never reaches the connection's next request.
func (w *previewWriter) endWith(ctx context.Context) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)

		rc := http.NewResponseController(w.ResponseWriter)
		_ = rc.SetWriteDeadline(time.Unix(1, 0)) //nolint:errcheck // a writer with no deadlines, or one hijacked, has another end
		_ = rc.SetReadDeadline(time.Unix(1, 0))  //nolint:errcheck // a writer with no deadlines, or one hijacked, has another end
	})

	return func() {
		if !stop() {
			<-done
		}
	}
}

// previewProxy is the reverse proxy a request is sent to its guest through.
func (s *Server) previewProxy(b *previewBinding) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite:        func(pr *httputil.ProxyRequest) { s.rewritePreview(pr, b) },
		Transport:      b.transport,
		FlushInterval:  -1,
		ModifyResponse: modifyPreviewResponse,
		ErrorLog:       slog.NewLogLogger(s.opts.Log.Handler(), slog.LevelDebug),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			s.opts.Log.Info("a preview could not be reached", "workspace", b.target.Workspace, "error", err)
			noStore(w)
			http.Error(w, "the preview could not be reached", http.StatusBadGateway)
		},
	}
}

// rewritePreview is what a request to a guest carries: everything the person's browser
// sent, but billet's own cookies and credentials, and a front end's, taken out (ADR-040),
// and forwarding headers written fresh from what the edge knows. The Host is the
// preview's, as the browser wrote it.
func (s *Server) rewritePreview(pr *httputil.ProxyRequest, b *previewBinding) {
	// ONE AUTHORITY FOR THE TRANSPORT, whatever port the browser wrote, so a binding's
	// connections are counted together; the guest is sent the Host the browser wrote.
	pr.Out.URL.Scheme = "http"
	pr.Out.URL.Host = previewAuthority
	pr.Out.Host = pr.In.Host

	// THE GUEST'S INFORMATIONAL ANSWERS ARE COUNTED, and the request aborted at the bound.
	// The proxy forwards each answer to the browser just before this hook sees it, and a
	// hook installed after the proxy's has its answer discarded (httptrace calls the newer
	// first and returns the older's), so the bound is reached rather than passed: at most
	// previewInformational reach the browser.
	var informational atomic.Int32

	pr.Out = pr.Out.WithContext(httptrace.WithClientTrace(pr.Out.Context(), &httptrace.ClientTrace{
		Got1xxResponse: func(int, textproto.MIMEHeader) error {
			if informational.Add(1) >= previewInformational {
				return errors.New("edge: the guest sent as many informational answers as a preview may")
			}

			return nil
		},
	}))

	h := pr.Out.Header
	reserved := func(name, _ string) bool {
		return webauth.BilletCookie(name) || slices.Contains(webauth.FrontDoorCookies, name) || s.assertionCookie(name)
	}
	// A BREACH OF THE PREVIEW CONTRACT IS SAID, once a binding, read from the request as
	// the browser sent it (ADR-045): it was counted as it arrived, and is served stripped.
	s.warnBreaches(pr.In.Header, b)
	webauth.StripCookies(h)
	webauth.StripFrontDoor(h)
	s.stripAssertions(h)

	if s.billetCredential(h.Values("Authorization")) {
		h.Del("Authorization")
	}
	s.stripMintedTokens(h)
	// A RESERVED NAME HOWEVER IT WAS SPELLED: StripCookies reads a name trimmed of spaces
	// and tabs alone, and the cookie the guest is sent is rewritten trimmed of every
	// space, so a name behind a no-break space would reach it as the name it spells.
	dropCookies(h, reserved)

	// THE FORWARDING HEADERS ARE THE EDGE'S ALONE: whatever the browser or a hop before
	// wrote is dropped, and the scheme is the preview origin's, not the relay's.
	for name := range h {
		if strings.HasPrefix(http.CanonicalHeaderKey(name), "X-Forwarded-") {
			delete(h, name)
		}
	}

	h.Del("Forwarded")
	pr.SetXForwarded()

	proto := "http"
	if s.opts.Secure {
		proto = "https"
	}

	h.Set("X-Forwarded-Proto", proto)
}

// The reasons a preview request is counted as breaching the preview contract
// (ADR-045): what a front end covering the preview domain adds, which the edge took
// out before the guest was sent the request.
const (
	BreachCloudflareAccess = "cloudflare_access"
	BreachAssertion        = "assertion"
	BreachIssuerToken      = "issuer_token"
)

// PreviewBreaches is every reason a breach is counted by, for a counter to report
// from the start.
func PreviewBreaches() []string {
	return []string{BreachAssertion, BreachCloudflareAccess, BreachIssuerToken}
}

// PreviewObserver is told of each breach of the preview contract a request showed,
// by reason; internal/metrics satisfies it without importing the edge.
type PreviewObserver interface {
	PreviewStripped(reason string)
}

// breaches is what h, a request as the browser sent it, carries that a front end
// covering the preview domain adds: each reason once, and the fields and cookies that
// showed it, by name.
func (s *Server) breaches(h http.Header) ([]string, map[string]bool) {
	var reasons []string
	names := map[string]bool{}
	add := func(reason, name string) {
		if !slices.Contains(reasons, reason) {
			reasons = append(reasons, reason)
		}
		names[name] = true
	}

	cookies := cookieNames(h)
	for name := range h {
		canonical := http.CanonicalHeaderKey(name)
		for _, prefix := range webauth.FrontDoorHeaderPrefixes {
			if strings.HasPrefix(canonical, prefix) {
				add(BreachCloudflareAccess, canonical)
			}
		}
		if strings.Contains(strings.ToLower(canonical), "authorization") {
			if s.credentialIn(h.Values(name)).issued == issuerEdge {
				add(BreachIssuerToken, canonical)
			}
		}
	}
	for _, c := range webauth.FrontDoorCookies {
		if cookies[c] {
			add(BreachCloudflareAccess, "cookie "+c)
		}
	}
	for _, issuer := range s.opts.Issuers {
		a := issuer.Assertion
		if a == nil {
			continue
		}
		if a.Header != "" && len(h.Values(a.Header)) > 0 {
			add(BreachAssertion, http.CanonicalHeaderKey(a.Header))
		}
		if a.Cookie != "" && cookies[a.Cookie] {
			add(BreachAssertion, "cookie "+a.Cookie)
		}
	}

	return reasons, names
}

// countBreaches counts, by reason, what a request to a preview host carries that a front
// end adds: once a request, as it arrives, whether it is then handed off, redeemed or
// proxied, so a front end covering the preview domain is counted even before anyone has
// a preview session.
func (s *Server) countBreaches(h http.Header) {
	o := s.opts.Previews.Observer
	if o == nil {
		return
	}
	reasons, _ := s.breaches(h)
	for _, r := range reasons {
		o.PreviewStripped(r)
	}
}

// warnBreaches warns once for b of what h, the request as the browser sent it, carries
// that a front end adds, naming the fields and cookies, never what they hold.
func (s *Server) warnBreaches(h http.Header, b *previewBinding) {
	if b.breachWarned.Load() {
		return
	}
	reasons, names := s.breaches(h)
	if len(reasons) == 0 || !b.breachWarned.CompareAndSwap(false, true) {
		return
	}
	s.opts.Log.Warn("a request to a preview carried what a front end adds; none of it reaches the guest, "+
		"but the preview contract is not kept: no identity front end may cover the preview domain (ADR-045)",
		"workspace", b.target.Workspace,
		"fields", strings.Join(slices.Sorted(maps.Keys(names)), ", "))
}

// cookiePairs is each cookie h carries and its name, in step, the name as the edge
// reads one: trimmed of every kind of space, so a name a browser would never send (one
// behind a no-break space) is still read as the name it spells.
func cookiePairs(h http.Header) ([]string, []string) {
	var names, pairs []string
	for _, line := range h.Values("Cookie") {
		for _, cookie := range strings.Split(line, ";") {
			c := strings.TrimSpace(cookie)
			name, _, _ := strings.Cut(c, "=")
			if name = strings.TrimSpace(name); c != "" {
				names, pairs = append(names, name), append(pairs, c)
			}
		}
	}

	return names, pairs
}

// cookieNames is the name of every cookie h carries, as cookiePairs reads one.
func cookieNames(h http.Header) map[string]bool {
	names, _ := cookiePairs(h)
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}

	return set
}

// assertionCookie says name is the cookie a configured issuer reads a proxy's
// assertion from.
func (s *Server) assertionCookie(name string) bool {
	for _, issuer := range s.opts.Issuers {
		if issuer.Assertion != nil && issuer.Assertion.Cookie != "" && issuer.Assertion.Cookie == name {
			return true
		}
	}

	return false
}

// stripAssertions takes out the header and the cookie each configured issuer reads
// a proxy's assertion from, whatever proxy it is: a front door that also covers
// the preview domain would otherwise hand the guest a token the edge accepts as
// the person's bearer. Cloudflare's are StripFrontDoor's.
func (s *Server) stripAssertions(h http.Header) {
	for _, issuer := range s.opts.Issuers {
		if issuer.Assertion == nil {
			continue
		}
		if issuer.Assertion.Header != "" {
			h.Del(issuer.Assertion.Header)
		}
		if issuer.Assertion.Cookie != "" {
			dropCookies(h, func(name, _ string) bool { return name == issuer.Assertion.Cookie })
		}
	}
}

// dropCookies rebuilds the Cookie field without the cookies drop names, joined as
// a browser joins them.
func dropCookies(h http.Header, drop func(name, cookie string) bool) {
	lines := h.Values("Cookie")
	if len(lines) == 0 {
		return
	}

	var kept []string
	names, pairs := cookiePairs(h)
	for i, c := range pairs {
		if !drop(names[i], c) {
			kept = append(kept, c)
		}
	}
	h.Del("Cookie")
	if len(kept) > 0 {
		h.Set("Cookie", strings.Join(kept, "; "))
	}
}

// stripMintedTokens takes a whole billet token out of every field a guest would be
// sent, not only Authorization: a client that sends its key as X-API-Key would
// otherwise hand the guest the key. A field whose name says it carries an
// authorization, as a hop's copy of the original (X-Original-Authorization) does,
// is read as Authorization is, Basic and a trusted issuer's token included. A field
// holding one is dropped; a cookie holding one is dropped alone, so the
// application's other cookies still reach it.
func (s *Server) stripMintedTokens(h http.Header) {
	for name, values := range h {
		canonical := http.CanonicalHeaderKey(name)
		if canonical == "Cookie" {
			continue
		}
		if strings.Contains(strings.ToLower(canonical), "authorization") && s.billetCredential(values) {
			delete(h, name)

			continue
		}
		for _, v := range values {
			if holdsBilletToken(v) {
				delete(h, name)

				break
			}
		}
	}

	dropCookies(h, func(_, cookie string) bool { return holdsBilletToken(cookie) })
}

// mintedTokenChars is how many characters follow a billet token's prefix: 256 bits
// in base64url. An occurrence inside a value that is not a credential's start is
// taken for billet's only at that length, so an application's own parameter that
// happens to begin with a prefix (a Digest username of bak_admin) is forwarded.
const mintedTokenChars = 43

// holdsBilletToken says v holds a whole billet token anywhere, at its whole length
// and whatever precedes it, as a parameter, a Basic credential or a folded field
// would carry one.
func holdsBilletToken(v string) bool {
	for _, prefix := range billetTokenPrefixes {
		for i := 0; ; {
			at := strings.Index(v[i:], prefix)
			if at < 0 {
				break
			}
			at += i
			// A WHOLE MINTED TOKEN, whatever precedes it: a guest handed "x" and a key
			// need only drop the "x". After a character a token is not written in, a run
			// of at least its length is one; after one it is, only a run of exactly its
			// length that then ends is, so the middle of an application's own random
			// token (a JWT's signature) is not taken for billet's one time in ten
			// thousand.
			run := tokenRun(v[at+len(prefix):])
			bounded := at == 0 || tokenRun(v[at-1:at]) == 0
			if (bounded && run >= mintedTokenChars) || run == mintedTokenChars {
				return true
			}
			i = at + 1
		}
	}

	return false
}

// tokenRun is how many base64url characters s begins with, counted no further than
// one past a minted token's length: the rule asks only fewer, exactly or more, and a
// scan that walked a long run again at each prefix inside it would be quadratic.
func tokenRun(s string) int {
	n := 0
	for _, c := range s {
		if n > mintedTokenChars ||
			!strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_", c) {
			break
		}
		n++
	}

	return n
}

// decodeBasic is a Basic credential's user and password as it encodes them, read in
// any of base64's alphabets, padded or not: a client that writes it unpadded or
// URL-safe still sends what it encodes.
func decodeBasic(credential string) (string, bool) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding,
		base64.RawURLEncoding} {
		if decoded, err := enc.DecodeString(credential); err == nil {
			return string(decoded), true
		}
	}

	return "", false
}

// startsBilletToken says a credential begins with one of billet's prefixes.
func startsBilletToken(credential string) bool {
	for _, prefix := range billetTokenPrefixes {
		if strings.HasPrefix(credential, prefix) {
			return true
		}
	}

	return false
}

// billetCredential says an Authorization header carries a credential of billet's own: a
// billet token, or a token from an issuer this control plane trusts. The scheme is read
// as RFC 9110 writes it, in any case and after any space or tab, so no spelling of it
// carries a billet token through; a Basic credential is read decoded, its user and its
// password each; and a value a hop folded from two fields is read as each. Anything else
// is the application's, and is forwarded.
func (s *Server) billetCredential(values []string) bool {
	found := s.credentialIn(values)

	return found.minted || found.issued != issuerNone
}

// credentials is what credentialIn found in a field's values: a credential of billet's
// own minting, and the surest a trusted issuer's token was the edge's.
type credentials struct {
	minted bool
	issued issuerReading
}

// issuerReading is what a token naming a trusted issuer is to the edge, read by its
// audience: none, one whose audience could not be read (could-not-tell, which is
// dropped as the edge's but proves no front end), or one for the edge's own audience.
type issuerReading int

const (
	issuerNone issuerReading = iota
	issuerUnsure
	issuerEdge
)

// credentialIn is billetCredential's reading of every value and every part, saying
// what it found: a minted token in one never hides an issuer's token in another.
func (s *Server) credentialIn(values []string) credentials {
	var found credentials
	issued := func(r issuerReading) { found.issued = max(found.issued, r) }

	parts := make([]string, 0, len(values))
	for _, v := range values {
		if holdsBilletToken(v) {
			found.minted = true
		}
		parts = append(parts, strings.Split(v, ",")...)
	}

	for _, v := range parts {
		v = strings.Trim(v, " \t")

		// THE SCHEME ENDS AT THE FIRST SPACE OR TAB; a value with none is a credential alone.
		scheme, credential := "", v
		if end := strings.IndexAny(v, " \t"); end >= 0 {
			scheme, credential = v[:end], strings.Trim(v[end:], " \t")
		}

		// A BILLET TOKEN IS BILLET'S UNDER ANY SCHEME, or none: the edge accepts it only as a
		// bearer token, and a guest is sent it under no other either. So is a trusted
		// issuer's token, which the edge accepts as a bearer token and a guest could replay.
		if startsBilletToken(credential) {
			found.minted = true
		}
		issued(s.issuerToken(credential))

		// A BASIC CREDENTIAL IS READ AS WHAT IT ENCODES: a key given as its user or its
		// password is still the key, held to the whole-length rule a parameter is, so an
		// account the application named bak_admin is its own.
		if strings.EqualFold(scheme, "Basic") {
			decoded, ok := decodeBasic(credential)
			if !ok {
				continue
			}
			user, password, _ := strings.Cut(decoded, ":")
			if holdsBilletToken(decoded) {
				found.minted = true
			}
			issued(s.issuerToken(user))
			issued(s.issuerToken(password))
		}
	}

	return found
}

// issuerToken is what a credential naming an issuer this control plane trusts is to
// the edge.
//
// ONLY ONE FOR THE EDGE'S OWN AUDIENCE IS THE EDGE'S (#1118, ADR-045), read unverified
// by the audience the issuer's verifier takes: an application signing its people in
// at the same identity provider holds a token for its own client, which the edge would
// refuse, and its guest is handed it. One whose audience cannot be read is
// could-not-tell: dropped as the edge's, never counted as a front end's.
func (s *Server) issuerToken(credential string) issuerReading {
	iss, ok := oidc.IssuerOf(credential)
	if !ok {
		return issuerNone
	}
	issuer, trusted := s.issuerNamed(iss)
	if !trusted {
		return issuerNone
	}

	switch holds, readable := oidc.AudienceOf(credential, issuer.Verifier.Audience()); {
	case !readable:
		return issuerUnsure
	case holds:
		return issuerEdge
	}

	return issuerNone
}

// modifyPreviewResponse is a guest's answer as a browser is sent it: kept out of every
// shared cache, since a preview is its owner's alone; none of billet's cookies set; and a
// protocol switch only to the protocol the request asked for, else refused, which closes
// the guest's connection.
func modifyPreviewResponse(resp *http.Response) error {
	if resp.StatusCode == http.StatusSwitchingProtocols {
		asked, got := resp.Request.Header.Get("Upgrade"), resp.Header.Get("Upgrade")
		if !protocolToken(got) || !protocolToken(asked) || !strings.EqualFold(got, asked) ||
			len(resp.Header.Values("Upgrade")) != 1 {
			return errors.New("edge: the guest switched to a protocol the request did not ask for")
		}
	}

	resp.Header.Set("Cache-Control", "private, no-store")

	// NO SHARED CACHE IS TOLD OTHERWISE by a header a CDN reads before Cache-Control.
	for _, name := range previewCacheHeaders {
		resp.Header.Del(name)
	}

	webauth.FilterSetCookies(resp.Header)

	// A COOKIE SET IN A TRAILER IS NONE OF THE GUEST'S TO SET: dropped from those it
	// announces now, and from those it sends at the end, before the proxy copies them.
	filterTrailer(resp.Trailer)

	if resp.Body != nil && resp.StatusCode != http.StatusSwitchingProtocols {
		resp.Body = &trailerFilter{ReadCloser: resp.Body, resp: resp}
	}

	return nil
}

// previewCacheHeaders are the headers a shared cache reads in place of Cache-Control,
// which a guest may not set.
var previewCacheHeaders = []string{"CDN-Cache-Control", "Cloudflare-CDN-Cache-Control", "Surrogate-Control",
	"X-Accel-Expires"}

// protocolToken says v is one protocol an upgrade names: a nonempty RFC 9110 token, with
// a version after a slash as RFC 9110's protocol allows, so its comparison is ASCII's.
func protocolToken(v string) bool {
	name, version, versioned := strings.Cut(v, "/")

	return httpToken(name) && (!versioned || httpToken(version))
}

// httpToken says v is a nonempty RFC 9110 token.
func httpToken(v string) bool {
	if v == "" {
		return false
	}

	for i := range len(v) {
		c := v[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') &&
			!strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)) {
			return false
		}
	}

	return true
}

// trailerFilter is a guest's body that, once read to its end, drops every Set-Cookie its
// trailers carry, which the transport fills in only then.
type trailerFilter struct {
	io.ReadCloser

	resp *http.Response
}

func (t *trailerFilter) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if err != nil {
		filterTrailer(t.resp.Trailer)
	}

	return n, err
}

// filterTrailer drops from a guest's trailers every cookie, and every cache header the
// guest may not set.
func filterTrailer(trailer http.Header) {
	delete(trailer, "Set-Cookie")
	delete(trailer, "Cache-Control")

	for _, name := range previewCacheHeaders {
		trailer.Del(name)
	}
}

// previewSessionFor is the preview session the request's cookie names, on this host.
func (s *Server) previewSessionFor(r *http.Request, host string) (*previewSession, bool) {
	token, ok := s.cookies.PreviewToken(r)
	if !ok {
		return nil, false
	}

	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()

	ps, ok := s.previews.sessions[token.Hash()]
	if !ok || ps.host != host || !s.opts.Now().Before(ps.expires) {
		return nil, false
	}

	return ps, true
}

// reserveHandOff holds a place for one more hand-off of the parent session hashed as
// parent, false when its codes and the hand-offs being authorised for it already fill
// previewPerParent: concurrent authorisations are counted before any has read anything.
func (s *Server) reserveHandOff(parent string) bool {
	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()

	n, all := s.previews.inflight[parent], len(s.previews.codes)

	for _, c := range s.previews.codes {
		if c.parentHash == parent {
			n++
		}
	}

	for _, waiting := range s.previews.inflight {
		all += waiting
	}

	// THE PARENT'S BOUND AND THE STORE'S, both before anything is read.
	if n >= previewPerParent || all >= previewHeld {
		return false
	}

	s.previews.inflight[parent]++

	return true
}

// publishHandOff turns the place reserveHandOff held for c's parent into c, under one
// lock, so the hand-off is never counted twice; false, its place given back, when as many
// codes are held in all as may be.
func (s *Server) publishHandOff(hash string, c *previewCode) bool {
	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()

	s.previews.inflight[c.parentHash]--

	if s.previews.inflight[c.parentHash] <= 0 {
		delete(s.previews.inflight, c.parentHash)
	}

	if len(s.previews.codes) >= previewHeld {
		return false
	}

	s.previews.codes[hash] = c

	return true
}

// releaseHandOff gives back a place reserveHandOff held.
func (s *Server) releaseHandOff(parent string) {
	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()

	s.previews.inflight[parent]--

	if s.previews.inflight[parent] <= 0 {
		delete(s.previews.inflight, parent)
	}
}

// spentCode is one code a redemption's URL carried, and the hand-off it was, nil for one
// this control plane does not hold.
type spentCode struct {
	raw  string
	held *previewCode
}

// spendCodes removes every hand-off code r's URL carries, read field by field so that a
// malformed field elsewhere hides none, and clears each one's hand-off cookie: answered
// in the URL's order.
func (s *Server) spendCodes(w http.ResponseWriter, r *http.Request) []spentCode {
	var codes []spentCode

	for field := range strings.SplitSeq(r.URL.RawQuery, "&") {
		key, value, _ := strings.Cut(field, "=")
		if k, err := url.QueryUnescape(key); err != nil || k != "code" {
			continue
		}

		raw, err := url.QueryUnescape(value)
		if err != nil {
			raw = ""
		}

		c := spentCode{raw: raw}

		if raw != "" {
			if held, ok := s.takeCode(webauth.Secret(raw).Hash()); ok {
				c.held = held
				http.SetCookie(w, s.cookies.ClearHandoff(held.proof))
			}
		}

		codes = append(codes, c)
	}

	return codes
}

// takeCode is a hand-off code, removed: a code is redeemed once.
func (s *Server) takeCode(hash string) (*previewCode, bool) {
	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()

	c, ok := s.previews.codes[hash]
	delete(s.previews.codes, hash)

	return c, ok
}

// holdPreview keeps a preview session, false when as many are held as may be, in all or
// for its parent session. A parent's earlier session on the same host is replaced, and
// ended: a browser opening a preview again holds one session for it, not one per visit.
func (s *Server) holdPreview(hash string, ps *previewSession) bool {
	s.previews.mu.Lock()

	var replaced []*previewSession

	mine := 0

	for h, held := range s.previews.sessions {
		if held.parentHash != ps.parentHash {
			continue
		}

		if held.host == ps.host {
			delete(s.previews.sessions, h)
			replaced = append(replaced, held)

			continue
		}

		mine++
	}

	full := len(s.previews.sessions) >= previewHeld || mine >= previewPerParent
	if !full {
		s.previews.sessions[hash] = ps
	}
	s.previews.mu.Unlock()

	for _, r := range replaced {
		r.end()
	}

	return !full
}

// reapPreviews forgets every hand-off code and preview session past its life, and closes
// the binding of every session nothing has used for previewIdle, so an abandoned preview
// holds no connection and has its workspace watched no longer. Run by the session watch,
// at its own cadence.
func (s *Server) reapPreviews(now time.Time) {
	s.previews.mu.Lock()

	for h, c := range s.previews.codes {
		if !now.Before(c.expires) {
			delete(s.previews.codes, h)
		}
	}

	for h, t := range s.previews.tickets {
		if !now.Before(t.expires) {
			delete(s.previews.tickets, h)
		}
	}

	var expired, held []*previewSession

	for h, ps := range s.previews.sessions {
		if !now.Before(ps.expires) {
			delete(s.previews.sessions, h)
			expired = append(expired, ps)

			continue
		}

		held = append(held, ps)
	}
	s.previews.mu.Unlock()

	// THE SESSION WATCH IS NEVER HELD by a session busy binding: a session's lock is never
	// held across a read (bindPreview), and one in use is not idle.
	for _, ps := range expired {
		ps.end()
	}

	for _, ps := range held {
		ps.idle(now)
	}
}

// idle closes the session's binding when nothing has used it for previewIdle; the next
// request binds it again. A session whose lock is held is in use, and is left.
func (ps *previewSession) idle(now time.Time) {
	var idle *previewBinding
	defer func() { idle.closeOutside() }()

	if !ps.mu.TryLock() {
		return
	}
	defer ps.mu.Unlock()

	if ps.binding != nil && now.Sub(ps.lastUsed) >= previewIdle && len(ps.slots) == 0 {
		idle = ps.binding
		ps.binding = nil
	}
}

// dropPreview forgets a preview session and ends what it opened.
func (s *Server) dropPreview(ps *previewSession) {
	s.previews.mu.Lock()
	for h, held := range s.previews.sessions {
		if held == ps {
			delete(s.previews.sessions, h)
		}
	}
	s.previews.mu.Unlock()

	ps.end()
}

// end ends the preview session for good: its binding and everything it opened, and any
// binding a request still holding it would make.
func (ps *previewSession) end() {
	var ended *previewBinding
	defer func() { ended.closeOutside() }()

	ps.mu.Lock()
	defer ps.mu.Unlock()

	ps.ended = true
	ended, ps.binding = ps.binding, nil
}

// hostOf is a request's host without its port, lowercased.
func hostOf(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}

	return strings.ToLower(host)
}

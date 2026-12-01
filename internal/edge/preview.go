package edge

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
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
}

// PreviewSource is where a preview's workspace is read and reached: the ledger and the
// node's relay channel, in a deployment.
type PreviewSource interface {
	// Target is the workspace id names: ErrNoWorkspace, ErrWorkspaceNotRunning, or any
	// other error for could-not-tell.
	Target(ctx context.Context, workspace string) (PreviewTarget, error)
	// Bind is a context ending with ctx, or once t's compute is no longer the
	// workspace's, it stops running, or that can no longer be read.
	Bind(ctx context.Context, t PreviewTarget) (context.Context, context.CancelFunc)
	// Dial is a connection to port on t's compute.
	Dial(ctx context.Context, t PreviewTarget, port uint16) (net.Conn, error)
}

// PreviewOptions is how the edge serves previews: how a host names one, the origin a
// preview is served at, and the source of its workspaces.
type PreviewOptions struct {
	Parse  func(host string) (port uint16, workspace string, ok bool)
	Origin func(port uint16, workspace string) string
	Source PreviewSource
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
	// previewSessionPath is where a preview origin redeems its hand-off code.
	previewSessionPath = "/__billet/preview/session"
	// billetTokenPrefix is how a billet API token begins (#517): never forwarded to a
	// guest.
	billetTokenPrefix = "bat_"
)

// previewCode is a hand-off from a control-plane session to one preview origin, single
// use.
type previewCode struct {
	host       string
	parentHash string
	returnPath string
	expires    time.Time
	sessionEnd time.Time
}

// previewSession is a preview origin's session: the parent session it was handed off
// from, by the hash of its token, which the edge already keeps, and the workspace and
// port its host names. Basis is why the person may reach it: "owner", the one basis
// there is until a workspace may be shared.
type previewSession struct {
	host       string
	parentHash string
	workspace  string
	port       uint16
	basis      string
	expires    time.Time
	slots      chan struct{}

	mu      sync.Mutex
	binding *previewBinding
}

// previewBinding is a preview session's workspace as it was authorised, and the life of
// what was opened under it: ended when the workspace moves or stops, or the preview
// session ends.
type previewBinding struct {
	target    PreviewTarget
	life      context.Context //nolint:containedctx // the binding's life, which every stream it opened ends with
	cancel    context.CancelFunc
	transport *http.Transport
}

// previews is the edge's preview state, on its own lock.
type previews struct {
	mu       sync.Mutex
	codes    map[string]*previewCode
	sessions map[string]*previewSession
	slots    chan struct{}
}

// handlePreview serves a request whose host is a preview's.
func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request, host string, port uint16, workspace string) {
	// THE NAME THE CONNECTION WAS OPENED FOR IS THE NAME THE REQUEST IS FOR: a request
	// for one preview sent on a connection made for another is refused, not served.
	if r.TLS != nil && !strings.EqualFold(r.TLS.ServerName, host) {
		http.Error(w, "this connection was not made for this host", http.StatusMisdirectedRequest)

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
		http.Error(w, http.StatusText(status), status)

		return
	}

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

	// A PREVIEW'S RESPONSE MAY BE LONG, a WebSocket longer: the edge's read and write
	// bounds are for its own small requests, and are lifted here. What ends it is its
	// authorisation, its binding or the person.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})  //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift
	_ = rc.SetWriteDeadline(time.Time{}) //nolint:errcheck // a server without deadlines answers ErrNotSupported, and has none to lift

	// THE REQUEST ENDS WITH ITS GRANT, and every connection it was sent on with its
	// binding (dialPreview), so a revocation and a move each end what is streaming.
	ctx, cancel := grant.Bind(r.Context())
	defer cancel()

	s.previewProxy(b).ServeHTTP(w, r.WithContext(ctx))
}

// toAuthorize sends a browser's navigation to the control plane's origin to be handed a
// preview session, and refuses anything else: only a navigation can follow a redirect
// back.
func (s *Server) toAuthorize(w http.ResponseWriter, r *http.Request, host string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "sign in to this preview first", http.StatusUnauthorized)

		return
	}

	q := url.Values{"host": {host}, "return": {returnPath(r.URL.RequestURI())}}
	http.Redirect(w, r, s.opts.Origin+"/previews/authorize?"+q.Encode(), http.StatusSeeOther)
}

// previewAuthorize hands a signed-in person's session off to one preview origin, on the
// control plane's own origin: only the person's session cookie authorises it, never a
// bearer token, which a browser following a redirect does not carry.
func (s *Server) previewAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	host := strings.ToLower(q.Get("host"))

	port, workspace, ok := s.opts.Previews.Parse(host)
	if !ok {
		http.Error(w, "that is not a preview's host", http.StatusBadRequest)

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

	grant, _, refused := s.session(r.Context(), token)
	switch {
	case refused == refuseNoSession || refused == refuseSignInAgain:
		s.toSignIn(w, r)

		return
	case refused != nil:
		refused.write(w, s.cookies)

		return
	}

	if _, status := s.authorizePreview(r.Context(), grant, port, workspace); status != http.StatusOK {
		http.Error(w, previewRefusal(status), status)

		return
	}

	code, err := webauth.NewSecret()
	if err != nil {
		http.Error(w, "a preview could not be opened just now", http.StatusServiceUnavailable)

		return
	}

	now := s.opts.Now()
	if !s.holdCode(code.Hash(), &previewCode{host: host, parentHash: token.Hash(),
		returnPath: returnPath(q.Get("return")), expires: now.Add(previewCodeLife), sessionEnd: grant.ExpiresAt}) {
		http.Error(w, "the control plane holds as many preview hand-offs as it may", http.StatusServiceUnavailable)

		return
	}

	http.Redirect(w, r, s.opts.Previews.Origin(port, workspace)+previewSessionPath+"?code="+
		url.QueryEscape(code.Reveal()), http.StatusSeeOther)
}

// toSignIn sends a person to sign in with GitHub and back to this request; a preview is
// reached only by its owner, by their GitHub id, so there is nowhere else to sign in.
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
// for, once.
func (s *Server) redeemPreview(w http.ResponseWriter, r *http.Request, host string) {
	raw := r.URL.Query().Get("code")
	if raw == "" || len(r.URL.Query()["code"]) != 1 {
		http.Error(w, "no hand-off code", http.StatusBadRequest)

		return
	}

	code, ok := s.takeCode(webauth.Secret(raw).Hash())

	now := s.opts.Now()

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
	}

	token, err := webauth.NewSecret()
	if err != nil {
		http.Error(w, "a preview could not be opened just now", http.StatusServiceUnavailable)

		return
	}

	port, workspace, _ := s.opts.Previews.Parse(host)
	ps := &previewSession{host: host, parentHash: code.parentHash, workspace: workspace, port: port,
		basis: "owner", expires: code.sessionEnd, slots: make(chan struct{}, previewStreams)}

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
	t, err := s.opts.Previews.Source.Target(ctx, workspace)

	switch {
	case errors.Is(err, ErrNoWorkspace):
		return PreviewTarget{}, http.StatusNotFound
	case err != nil && !errors.Is(err, ErrWorkspaceNotRunning):
		s.opts.Log.Warn("a preview's workspace could not be read", "workspace", workspace, "error", err)

		return PreviewTarget{}, http.StatusServiceUnavailable
	case !mayPreview(g, t, port):
		return PreviewTarget{}, http.StatusNotFound
	case errors.Is(err, ErrWorkspaceNotRunning):
		return PreviewTarget{}, http.StatusConflict
	}

	return t, http.StatusOK
}

// mayPreview says g may reach port of t: its owner, by GitHub's numeric id, while the
// grant still sees the workspace's repository, on a port the workspace lets a preview
// reach. Nothing is a yes by default: no owner, no id, no repository or no ports refuse.
func mayPreview(g *webauth.Grant, t PreviewTarget, port uint16) bool {
	p := g.Principal

	return p.Kind == webauth.KindGitHub && p.SubjectID != "" && t.OwnerID != 0 &&
		p.SubjectID == strconv.FormatInt(t.OwnerID, 10) && t.Repository != "" &&
		g.Scope().Sees(t.Repository) && slices.Contains(t.Ports, port)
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
// the status a refusal answers with when it cannot be.
func (s *Server) bindPreview(ctx context.Context, ps *previewSession, g *webauth.Grant, port uint16,
	workspace string,
) (*previewBinding, int) {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	if b := ps.binding; b != nil && b.life.Err() == nil {
		// THE GRANT IS JUDGED AT EVERY REQUEST, the binding only when it ends: a
		// narrowed scope or another person's session refuses at once.
		if !mayPreview(g, b.target, port) {
			return nil, http.StatusNotFound
		}

		return b, http.StatusOK
	}

	if ps.binding != nil {
		ps.binding.close()
		ps.binding = nil
	}

	t, status := s.authorizePreview(ctx, g, port, workspace)
	if status != http.StatusOK {
		return nil, status
	}

	// THE BINDING LIVES AS LONG AS THE EDGE, not the request that made it.
	life, cancel := s.opts.Previews.Source.Bind(s.base, t)

	b := &previewBinding{target: t, life: life, cancel: cancel}
	b.transport = &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return s.dialPreview(b, port)
		},
		DisableCompression:  true,
		MaxIdleConns:        previewStreams,
		MaxIdleConnsPerHost: previewStreams,
		IdleConnTimeout:     90 * time.Second,
	}
	ps.binding = b

	return b, http.StatusOK
}

// dialPreview opens a stream to the binding's workspace port, which ends with the
// binding: a connection the transport pools is never reused past it.
func (s *Server) dialPreview(b *previewBinding, port uint16) (net.Conn, error) {
	conn, err := s.opts.Previews.Source.Dial(b.life, b.target, port)
	if err != nil {
		return nil, err
	}

	stop := context.AfterFunc(b.life, func() { _ = conn.Close() })

	return &boundConn{Conn: conn, stop: stop}, nil
}

// boundConn is a connection closed when the binding it was opened under ends.
type boundConn struct {
	net.Conn

	stop func() bool
}

func (c *boundConn) Close() error {
	c.stop()

	return c.Conn.Close()
}

// close ends the binding and everything it opened.
func (b *previewBinding) close() {
	b.cancel()
	b.transport.CloseIdleConnections()
}

// previewProxy is the reverse proxy a request is sent to its guest through.
func (s *Server) previewProxy(b *previewBinding) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite:        s.rewritePreview,
		Transport:      b.transport,
		FlushInterval:  -1,
		ModifyResponse: modifyPreviewResponse,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			s.opts.Log.Info("a preview could not be reached", "workspace", b.target.Workspace, "error", err)
			http.Error(w, "the preview could not be reached", http.StatusBadGateway)
		},
	}
}

// rewritePreview is what a request to a guest carries: everything the person's browser
// sent, but billet's own cookies and credentials, and a front end's, taken out (ADR-040),
// and forwarding headers written fresh. The Host is the preview's, as the browser wrote
// it.
func (s *Server) rewritePreview(pr *httputil.ProxyRequest) {
	pr.Out.URL.Scheme = "http"
	pr.Out.URL.Host = pr.In.Host
	pr.Out.Host = pr.In.Host

	h := pr.Out.Header
	webauth.StripCookies(h)

	for _, name := range webauth.FrontDoorHeaders {
		h.Del(name)
	}

	if s.billetCredential(h.Values("Authorization")) {
		h.Del("Authorization")
	}

	pr.SetXForwarded()
}

// billetCredential says an Authorization header carries a credential of billet's own: a
// billet API token, or a bearer token from an issuer this control plane trusts. Anything
// else is the application's, and is forwarded.
func (s *Server) billetCredential(values []string) bool {
	for _, v := range values {
		raw, ok := strings.CutPrefix(v, "Bearer ")
		if !ok {
			continue
		}

		raw = strings.TrimSpace(raw)
		if strings.HasPrefix(raw, billetTokenPrefix) {
			return true
		}

		if iss, ok := oidc.IssuerOf(raw); ok {
			if _, trusted := s.issuerNamed(iss); trusted {
				return true
			}
		}
	}

	return false
}

// modifyPreviewResponse drops a cookie a guest sets under one of billet's names: a guest
// must not overwrite its own preview session.
func modifyPreviewResponse(resp *http.Response) error {
	values := resp.Header.Values("Set-Cookie")
	if len(values) == 0 {
		return nil
	}

	resp.Header.Del("Set-Cookie")

	for _, v := range values {
		name, _, _ := strings.Cut(v, "=")
		if webauth.BilletCookie(strings.TrimSpace(name)) {
			continue
		}

		resp.Header.Add("Set-Cookie", v)
	}

	return nil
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

// holdCode keeps a hand-off code, false when as many are held as may be.
func (s *Server) holdCode(hash string, c *previewCode) bool {
	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()

	now := s.opts.Now()
	for h, held := range s.previews.codes {
		if !now.Before(held.expires) {
			delete(s.previews.codes, h)
		}
	}

	if len(s.previews.codes) >= previewHeld {
		return false
	}

	s.previews.codes[hash] = c

	return true
}

// takeCode is a hand-off code, removed: a code is redeemed once.
func (s *Server) takeCode(hash string) (*previewCode, bool) {
	s.previews.mu.Lock()
	defer s.previews.mu.Unlock()

	c, ok := s.previews.codes[hash]
	delete(s.previews.codes, hash)

	return c, ok
}

// holdPreview keeps a preview session, false when as many are held as may be.
func (s *Server) holdPreview(hash string, ps *previewSession) bool {
	s.previews.mu.Lock()

	now := s.opts.Now()

	var ended []*previewSession

	for h, held := range s.previews.sessions {
		if !now.Before(held.expires) {
			delete(s.previews.sessions, h)
			ended = append(ended, held)
		}
	}

	full := len(s.previews.sessions) >= previewHeld
	if !full {
		s.previews.sessions[hash] = ps
	}
	s.previews.mu.Unlock()

	for _, e := range ended {
		e.end()
	}

	return !full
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

// end ends the preview session's binding and everything it opened.
func (ps *previewSession) end() {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	if ps.binding != nil {
		ps.binding.close()
		ps.binding = nil
	}
}

// hostOf is a request's host without its port.
func hostOf(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}

	return strings.ToLower(host)
}

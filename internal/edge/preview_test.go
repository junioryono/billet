package edge

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/webauth"
)

const (
	previewDomain = "previews.example-preview.net"
	aWorkspace    = "0123456789abcdef0123456789abcdef"
	// aProof is a hand-off proof as a preview writes one, for a test that needs only its shape.
	aProof = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
)

func previewHostOf(port uint16, ws string) string {
	return "p" + strconv.Itoa(int(port)) + "-" + ws + "." + previewDomain
}

// parsePreview parses a preview host as the configuration does, for this domain.
func parsePreview(host string) (uint16, string, bool) {
	label, ok := strings.CutSuffix(host, "."+previewDomain)
	if !ok || strings.Contains(label, ".") {
		return 0, "", false
	}

	rest, ok := strings.CutPrefix(label, "p")
	if !ok {
		return 0, "", false
	}

	p, ws, ok := strings.Cut(rest, "-")
	if !ok || ws == "" {
		return 0, "", false
	}

	n, err := strconv.ParseUint(p, 10, 16)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != p {
		return 0, "", false
	}

	return uint16(n), ws, true
}

// fakeSource is a preview source over one guest: each workspace's target, which a test
// may change, a binding a test may end, and dials served by the guest's handler.
type fakeSource struct {
	mu      sync.Mutex
	targets map[string]PreviewTarget
	errs    map[string]error
	binds   []context.CancelFunc
	reads   int
	guest   http.Handler
	dials   int
	used    int
	closed  int
	// onTarget runs at each read of a workspace, as what else happens meanwhile.
	onTarget func()
	// bound is every target a binding was made for.
	bound []PreviewTarget
	// shares is each workspace's shares, person to the basis a share gives them, as the
	// source's proof through GitHub would answer it (#1322).
	shares map[string]map[int64]string
}

func (f *fakeSource) Target(_ context.Context, ws string, g *webauth.Grant) (PreviewTarget, error) {
	f.mu.Lock()

	f.reads++

	t, ok := f.targets[ws]
	err := f.errs[ws]

	// THE BASIS THE GRANT'S PERSON IS AUTHORISED ON: the owner's, or a share's.
	if id, named := g.Principal.GitHubID(); named && t.Basis == "" {
		switch basis := f.shares[ws][id]; {
		case id == t.OwnerID:
			t.Person, t.Basis = id, BasisOwner
		case basis != "":
			t.Person, t.Basis = id, basis
		}
	}

	if err == nil && !ok {
		err = ErrNoWorkspace
	}

	hook := f.onTarget
	f.mu.Unlock()

	// MEANWHILE: what the hook does happens after this read was taken.
	if hook != nil {
		hook()
	}

	return t, err
}

// Retarget answers as Target does, the grant the test's target names: the fake's one
// workspace stands on whatever grant the test set.
func (f *fakeSource) Retarget(ctx context.Context, t PreviewTarget, g *webauth.Grant) (PreviewTarget, error) {
	return f.Target(ctx, t.Workspace, g)
}

func (f *fakeSource) Bind(ctx context.Context, t PreviewTarget) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)

	f.mu.Lock()
	f.binds = append(f.binds, cancel)
	f.bound = append(f.bound, t)
	f.mu.Unlock()

	return ctx, cancel
}

func (f *fakeSource) Dial(context.Context, PreviewTarget, uint16) (net.Conn, error) {
	near, far := net.Pipe()

	f.mu.Lock()
	f.dials++
	guest := f.guest
	f.mu.Unlock()

	l := &oneConn{}
	l.conn = &endsListener{Conn: far, l: l}

	srv := &http.Server{Handler: guest, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }() //nolint:errcheck // the guest ends when its one connection does

	return &countedClose{Conn: near, f: f}, nil
}

func (f *fakeSource) Used(context.Context, PreviewTarget) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.used++
}

// countedClose counts the edge's closes of the connections it dialled.
type countedClose struct {
	net.Conn

	f    *fakeSource
	once sync.Once
}

func (c *countedClose) Close() error {
	c.once.Do(func() {
		c.f.mu.Lock()
		c.f.closed++
		c.f.mu.Unlock()
	})

	return c.Conn.Close()
}

// count is one of the fake's counters, read under its lock.
func (f *fakeSource) count(of func(*fakeSource) int) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return of(f)
}

func (f *fakeSource) readCount() int { return f.count(func(f *fakeSource) int { return f.reads }) }
func (f *fakeSource) dialCount() int { return f.count(func(f *fakeSource) int { return f.dials }) }
func (f *fakeSource) useCount() int  { return f.count(func(f *fakeSource) int { return f.used }) }

// setGuest replaces the guest's handler for the dials after it.
func (f *fakeSource) setGuest(h http.Handler) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.guest = h
}

// closes is how many dialled connections the edge has closed.
func (f *fakeSource) closes() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.closed
}

// endsListener is the guest's end of a dial, which closes its listener when the guest's
// server closes it, so the server's accept loop ends with it.
type endsListener struct {
	net.Conn

	l *oneConn
}

func (c *endsListener) Close() error {
	_ = c.l.Close()

	return c.Conn.Close()
}

// moved ends every binding, as the workspace moving to another compute does.
func (f *fakeSource) moved() {
	f.mu.Lock()
	binds := f.binds
	f.binds = nil
	f.mu.Unlock()

	for _, cancel := range binds {
		cancel()
	}
}

// oneConn is a listener that accepts one connection and then nothing.
type oneConn struct {
	mu   sync.Mutex
	conn net.Conn
	done chan struct{}
}

func (l *oneConn) Accept() (net.Conn, error) {
	l.mu.Lock()
	c := l.conn
	l.conn = nil
	if l.done == nil {
		l.done = make(chan struct{})
	}
	done := l.done
	l.mu.Unlock()

	if c != nil {
		return c, nil
	}

	<-done

	return nil, net.ErrClosed
}

func (l *oneConn) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.done == nil {
		l.done = make(chan struct{})
	}

	select {
	case <-l.done:
	default:
		close(l.done)
	}

	return nil
}

func (l *oneConn) Addr() net.Addr { return &net.TCPAddr{} }

// seen is what a guest was sent.
type seen struct {
	mu   sync.Mutex
	reqs []*http.Request
}

func (s *seen) last() *http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.reqs) == 0 {
		return nil
	}

	return s.reqs[len(s.reqs)-1]
}

// previewRig is the edge with previews, a signed-in owner, and a guest that answers
// with its path and records what it was sent.
type previewRig struct {
	*rig

	source *fakeSource
	guest  *seen
}

func newPreviewRig(t *testing.T) *previewRig {
	t.Helper()

	return newPreviewRigRechecking(t, 5*time.Minute)
}

// newPreviewRigRechecking is the rig with its sessions rechecked every recheck.
func newPreviewRigRechecking(t *testing.T, recheck time.Duration) *previewRig {
	t.Helper()

	r := newRig(t, nil)
	pr := &previewRig{rig: r, guest: &seen{}}
	pr.source = &fakeSource{
		targets: map[string]PreviewTarget{aWorkspace: {Workspace: aWorkspace, Repository: "acme/api", OwnerID: 1001,
			Compute: "c1", Ports: []uint16{3000}}},
		errs: map[string]error{},
		guest: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			pr.guest.mu.Lock()
			pr.guest.reqs = append(pr.guest.reqs, req.Clone(t.Context()))
			pr.guest.mu.Unlock()

			http.SetCookie(w, &http.Cookie{Name: "app", Value: "kept"})
			http.SetCookie(w, &http.Cookie{Name: "__Host-billet-preview", Value: "planted"})
			http.SetCookie(w, &http.Cookie{Name: "billet-session", Value: "planted"})
			_, _ = io.WriteString(w, "guest "+req.URL.Path) //nolint:errcheck // the test reads what came back
		}),
	}

	srv, err := New(t.Context(), Options{Origin: origin, Secure: true, Lifetime: 12 * time.Hour,
		Recheck: recheck, Served: webauth.NewScope([]string{"acme"}, nil), Store: r.store, GitHub: r.gh,
		Issuers: []Issuer{{Route: "corp", Verifier: r.issuer, Grant: webauth.NewScope(nil, []string{"acme/infra"})}},
		API:     r.api, Schema: []byte(`{}`), Now: r.clock.Now, Log: slog.New(slog.DiscardHandler),
		Previews: &PreviewOptions{Domain: previewDomain, Parse: parsePreview, Source: pr.source,
			Origin: func(port uint16, ws string) string { return "https://" + previewHostOf(port, ws) }}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	r.srv, r.h = srv, srv.Handler()

	return pr
}

// at is a request to target on host, sent through the edge.
func (pr *previewRig) at(method, host, target string, edit func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(pr.t.Context(), method, "https://"+host+target, http.NoBody)
	if edit != nil {
		edit(req)
	}

	rec := httptest.NewRecorder()
	pr.h.ServeHTTP(rec, req)

	return rec
}

// openPreview walks a signed-in browser through the hand-off to a preview of port 3000, and
// answers the preview cookie it was given.
func (pr *previewRig) openPreview(b signedIn) *http.Cookie {
	pr.t.Helper()

	host := previewHostOf(3000, aWorkspace)

	first := pr.at(http.MethodGet, host, "/page?x=1", nil)
	if first.Code != http.StatusSeeOther {
		pr.t.Fatalf("a preview without its session answered %d, want a redirect to be authorised", first.Code)
	}

	to, err := url.Parse(first.Header().Get("Location"))
	if err != nil || to.Scheme+"://"+to.Host != origin || to.Path != "/previews/authorize" {
		pr.t.Fatalf("the preview sent the browser to %q, want the control plane's /previews/authorize", to)
	}

	handoff := handoffOf(first)
	if handoff == nil || !handoff.HttpOnly || !handoff.Secure {
		pr.t.Fatalf("the preview set the hand-off cookie %+v", handoff)
	}

	back := pr.authorize(b, to.RequestURI())

	redeem := pr.at(http.MethodGet, host, back.RequestURI(), func(req *http.Request) { req.AddCookie(handoff) })
	if redeem.Code != http.StatusSeeOther || redeem.Header().Get("Location") != "/page?x=1" {
		pr.t.Fatalf("the hand-off answered %d to %q", redeem.Code, redeem.Header().Get("Location"))
	}

	c := cookiesOf(redeem)["__Host-billet-preview"]
	if c == nil || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" {
		pr.t.Fatalf("the preview cookie is %+v", c)
	}

	return c
}

// handoffOf is the hand-off cookie an answer set: one, named for its transaction.
func handoffOf(rec *httptest.ResponseRecorder) *http.Cookie {
	var found *http.Cookie

	for name, c := range cookiesOf(rec) {
		if strings.HasPrefix(name, "__Host-billet-preview-handoff-") && c.MaxAge > 0 {
			if found != nil {
				return nil
			}

			found = c
		}
	}

	return found
}

// authorize asks the control plane to hand b's session off, and answers where it sent the
// browser.
func (pr *previewRig) authorize(b signedIn, target string) *url.URL {
	pr.t.Helper()

	auth := pr.do(http.MethodGet, target, b.send)
	if auth.Code != http.StatusSeeOther {
		pr.t.Fatalf("authorize answered %d: %s", auth.Code, auth.Body)
	}

	back, err := url.Parse(auth.Header().Get("Location"))
	if err != nil || back.Path != previewSessionPath {
		pr.t.Fatalf("authorize sent the browser to %q, want a preview's hand-off", back)
	}

	return back
}

// handOff begins a hand-off to host as a browser does, and answers the hand-off cookie
// the preview set and where the control plane then sent the browser.
func (pr *previewRig) handOff(b signedIn, host string) (*http.Cookie, *url.URL) {
	pr.t.Helper()

	first := pr.at(http.MethodGet, host, "/", nil)

	to, err := url.Parse(first.Header().Get("Location"))
	if err != nil {
		pr.t.Fatal(err)
	}

	return handoffOf(first), pr.authorize(b, to.RequestURI())
}

// AN OWNER'S PREVIEW IS HANDED OFF FROM THEIR SESSION AND REACHES ITS GUEST, on the
// preview's own origin and host, through the source the edge was given.
func TestAnOwnersPreviewIsHandedOffAndReachesItsGuest(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	cookie := pr.openPreview(pr.signIn())
	host := previewHostOf(3000, aWorkspace)

	got := pr.at(http.MethodGet, host, "/page?x=1", func(req *http.Request) { req.AddCookie(cookie) })
	if got.Code != http.StatusOK || got.Body.String() != "guest /page" {
		t.Fatalf("the preview answered %d %q, want the guest's page", got.Code, got.Body)
	}

	if req := pr.guest.last(); req == nil || req.Host != host {
		t.Fatalf("the guest was sent %+v, want the preview's host", req)
	}

	// WHAT THE GUEST SET UNDER BILLET'S NAMES IS DROPPED, its own kept.
	set := cookiesOf(got)
	if set["app"] == nil || set["__Host-billet-preview"] != nil || set["billet-session"] != nil {
		t.Errorf("the guest's cookies reached the browser as %v; want its own alone", set)
	}

	// A WINDOW-LEVEL CHECK OF THE CONTROL PLANE'S OWN HEADERS: none is put on a guest's
	// answer, which is the application's to set.
	if got.Header().Get("Content-Security-Policy") != "" {
		t.Error("the control plane's own headers were put on a guest's answer")
	}
}

// A HAND-OFF CODE IS REDEEMED ONCE, ON ITS OWN HOST, WITHIN A MINUTE.
func TestAHandOffCodeIsRedeemedOnceOnItsHostInTime(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		host    func(string) string
		advance time.Duration
		twice   bool
	}{
		"used twice":          {host: func(h string) string { return h }, twice: true},
		"another host":        {host: func(string) string { return previewHostOf(3001, aWorkspace) }},
		"another's workspace": {host: func(string) string { return previewHostOf(3000, strings.Repeat("b", 32)) }},
		"past its minute":     {host: func(h string) string { return h }, advance: previewCodeLife + time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			b := pr.signIn()
			host := previewHostOf(3000, aWorkspace)

			handoff, back := pr.handOff(b, host)
			pr.clock.advance(tc.advance)

			if tc.twice {
				first := pr.at(http.MethodGet, host, back.RequestURI(), func(req *http.Request) { req.AddCookie(handoff) })
				if first.Code != http.StatusSeeOther {
					t.Fatalf("the first redemption answered %d", first.Code)
				}
			}

			again := pr.at(http.MethodGet, tc.host(host), back.RequestURI(),
				func(req *http.Request) { req.AddCookie(handoff) })
			if again.Code != http.StatusForbidden || cookiesOf(again)["__Host-billet-preview"] != nil {
				t.Fatalf("%s: the redemption answered %d and set %v, want a refusal and no cookie", name,
					again.Code, cookiesOf(again))
			}
		})
	}
}

// A PREVIEW IS ITS OWNER'S, ON A PORT ITS WORKSPACE LISTS, WHILE THEIR GRANT SEES ITS
// REPOSITORY: anything else is a preview that does not exist, a workspace not running is
// said, and a workspace that cannot be read is could-not-tell.
func TestAPreviewIsOnlyItsOwnersOnAListedPort(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		target PreviewTarget
		err    error
		port   uint16
		want   int
	}{
		"another owner":          {target: PreviewTarget{Repository: "acme/api", OwnerID: 2002, Ports: []uint16{3000}}, port: 3000, want: http.StatusNotFound},
		"no owner recorded":      {target: PreviewTarget{Repository: "acme/api", Ports: []uint16{3000}}, port: 3000, want: http.StatusNotFound},
		"an unseen repo":         {target: PreviewTarget{Repository: "acme/secret", OwnerID: 1001, Ports: []uint16{3000}}, port: 3000, want: http.StatusNotFound},
		"an unlisted port":       {target: PreviewTarget{Repository: "acme/api", OwnerID: 1001, Ports: []uint16{3000}}, port: 22, want: http.StatusNotFound},
		"no ports at all":        {target: PreviewTarget{Repository: "acme/api", OwnerID: 1001}, port: 3000, want: http.StatusNotFound},
		"no such workspace":      {err: ErrNoWorkspace, port: 3000, want: http.StatusNotFound},
		"not running":            {target: PreviewTarget{Repository: "acme/api", OwnerID: 1001, Ports: []uint16{3000}}, err: ErrWorkspaceNotRunning, port: 3000, want: http.StatusConflict},
		"not running, not yours": {target: PreviewTarget{Repository: "acme/api", OwnerID: 2002, Ports: []uint16{3000}}, err: ErrWorkspaceNotRunning, port: 3000, want: http.StatusNotFound},
		"could not tell":         {err: errors.New("the ledger did not answer"), port: 3000, want: http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			pr.source.targets[aWorkspace] = tc.target
			pr.source.errs[aWorkspace] = tc.err

			host := previewHostOf(tc.port, aWorkspace)
			got := pr.do(http.MethodGet, "/previews/authorize?"+url.Values{"host": {host}, "proof": {aProof}}.Encode(),
				pr.signIn().send)

			if got.Code != tc.want {
				t.Fatalf("%s: authorize answered %d %q, want %d", name, got.Code, got.Body, tc.want)
			}

			if strings.Contains(got.Body.String(), "ledger") {
				t.Errorf("%s: the refusal quoted what the source said: %q", name, got.Body)
			}
		})
	}
}

// ONLY THE OWNER'S GITHUB ID OWNS A PREVIEW: a GitHub person's, or the GitHub account an
// issuer's person linked; an unlinked issuer's subject, a person with no id, or the right
// login with another id previews nothing, and nor does a session an issuer holds to its
// proxy's assertion, which a preview's requests cannot carry, nor one of an issuer the edge
// no longer serves.
func TestOnlyTheOwnersGitHubIDOwnsAPreview(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)

	// A PROXY'S ISSUER beside the rig's own, which holds its sessions to its assertion.
	proxy := &fakeIssuer{name: "https://proxy.example"}
	pr.srv.opts.Issuers = append(slices.Clone(pr.srv.opts.Issuers), Issuer{Route: "proxy", Verifier: proxy,
		Assertion: &AssertionSource{Header: "Cf-Access-Jwt-Assertion"}})

	ours := pr.issuer.Name()
	target := PreviewTarget{Repository: "acme/api", OwnerID: 1001, Ports: []uint16{3000}, Person: 1001,
		Basis: BasisOwner}
	scope := webauth.NewScope([]string{"acme"}, nil)
	far := time.Now().Add(time.Hour)

	for name, tc := range map[string]struct {
		p    webauth.Principal
		want bool
	}{
		"the owner": {webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "octocat",
			SubjectID: "1001"}, true},
		"another id": {webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "octocat",
			SubjectID: "1002"}, false},
		"no id": {webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "octocat"}, false},
		"an issuer's person linked to the owner": {webauth.Principal{Kind: webauth.KindOIDC, Issuer: ours,
			Subject: "u-1", SubjectID: "u-1", LinkedID: "1001", LinkedLogin: "octocat"}, true},
		"an issuer's person linked to another": {webauth.Principal{Kind: webauth.KindOIDC, Issuer: ours,
			Subject: "u-1", SubjectID: "u-1", LinkedID: "1002", LinkedLogin: "hubot"}, false},
		"an unlinked issuer's subject, the same id": {webauth.Principal{Kind: webauth.KindOIDC, Issuer: ours,
			Subject: "1001", SubjectID: "1001"}, false},
		"a proxy's person linked to the owner": {webauth.Principal{Kind: webauth.KindOIDC, Issuer: proxy.Name(),
			Subject: "u-1", SubjectID: "u-1", LinkedID: "1001", LinkedLogin: "octocat"}, false},
		"an issuer no longer served": {webauth.Principal{Kind: webauth.KindOIDC, Issuer: "https://gone.example",
			Subject: "u-1", SubjectID: "u-1", LinkedID: "1001", LinkedLogin: "octocat"}, false},
	} {
		g := webauth.NewGrant(t.Context(), tc.p, scope, far)

		if got := pr.srv.mayPreview(g, target, 3000); got != tc.want {
			t.Errorf("%s: may preview %t, want %t", name, got, tc.want)
		}
	}

	// A SHARE'S PERSON PREVIEWS ON THE BASIS THE SOURCE PROVED FOR THEM, and nobody else
	// does on it (#1322): not the owner's id, not another, and no basis at all is a no.
	hubot := webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "hubot", SubjectID: "1002"}
	octocat := webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github", Subject: "octocat", SubjectID: "1001"}

	for name, tc := range map[string]struct {
		p     webauth.Principal
		t     PreviewTarget
		scope webauth.Scope
		want  bool
	}{
		"a viewer": {hubot, PreviewTarget{Repository: "acme/api", OwnerID: 1001, Ports: []uint16{3000},
			Person: 1002, Basis: "viewer"}, scope, true},
		"a viewer who no longer sees the repository": {hubot, PreviewTarget{Repository: "acme/api",
			OwnerID: 1001, Ports: []uint16{3000}, Person: 1002, Basis: "viewer"},
			webauth.NewScope(nil, []string{"acme/other"}), false},
		"another person on a viewer's basis": {octocat, PreviewTarget{Repository: "acme/api", OwnerID: 1001,
			Ports: []uint16{3000}, Person: 1002, Basis: "viewer"}, scope, false},
		"no basis": {hubot, PreviewTarget{Repository: "acme/api", OwnerID: 1001, Ports: []uint16{3000},
			Person: 1002}, scope, false},
		"the owner's basis for another": {hubot, PreviewTarget{Repository: "acme/api", OwnerID: 1001,
			Ports: []uint16{3000}, Person: 1002, Basis: BasisOwner}, scope, false},
	} {
		g := webauth.NewGrant(t.Context(), tc.p, tc.scope, far)

		if got := pr.srv.mayPreview(g, tc.t, 3000); got != tc.want {
			t.Errorf("%s: may preview %t, want %t", name, got, tc.want)
		}
	}
}

// BILLET'S CREDENTIALS, AND A FRONT END'S, NEVER REACH A GUEST; THE APPLICATION'S DO. One
// request carries every one of them, and the guest is shown what it is sent.
func TestBilletsCredentialsNeverReachAGuest(t *testing.T) {
	t.Parallel()

	issuerToken := unsignedToken(`{"iss":"https://idp.example.com","sub":"u-1"}`)
	// A BASIC CREDENTIAL ONLY THE UNPADDED URL-SAFE ALPHABET DECODES: its encoding
	// holds a character the standard one does not, and its padded form differs.
	basicText := []byte("????:bak_" + strings.Repeat("A", 43))
	urlBasic := base64.RawURLEncoding.EncodeToString(basicText)
	if !strings.ContainsAny(urlBasic, "-_") || urlBasic == base64.URLEncoding.EncodeToString(basicText) {
		t.Fatalf("%q needs no unpadded URL-safe decoder", urlBasic)
	}
	wholeKey := "bak_" + strings.Repeat("Q", 43)

	for name, tc := range map[string]struct {
		authorization []string
		forwarded     bool
	}{
		"the application's bearer token":   {[]string{"Bearer app-token-123"}, true},
		"the application's basic auth":     {[]string{"Basic dXNlcjpwYXNz"}, true},
		"a billet API token":               {[]string{"Bearer bat_abcdef"}, false},
		"a billet refresh token":           {[]string{"Bearer brt_abcdef"}, false},
		"a trusted issuer's token":         {[]string{"Bearer " + issuerToken}, false},
		"the scheme in another case":       {[]string{"bEaReR bat_abcdef"}, false},
		"a tab after the scheme":           {[]string{"Bearer\tbat_abcdef"}, false},
		"a tab and a space after it":       {[]string{"Bearer\t bat_abcdef"}, false},
		"an issuer's after a tab":          {[]string{"Bearer\t " + issuerToken}, false},
		"a billet token as another scheme": {[]string{"Token bat_abcdef"}, false},
		"a billet token with no scheme":    {[]string{"brt_abcdef"}, false},
		"a device code":                    {[]string{"Bearer bdc_abcdef"}, false},
		"an authorisation code":            {[]string{"Bearer bac_abcdef"}, false},
		"an application's key":             {[]string{"Bearer bak_abcdef"}, false},
		"an application's key, any case":   {[]string{"BEARER bak_abcdef"}, false},
		"an application's key, no scheme":  {[]string{"bak_abcdef"}, false},
		"an application's key folded after the application's own": {
			[]string{"Bearer app-token-123, Bearer bak_abcdef"}, false},
		"a billet token folded after the application's own": {[]string{"Basic dXNlcjpwYXNz,Bearer bat_abcdef"}, false},
		"a trusted issuer's token folded after the application's own": {
			[]string{"Bearer app-token-123, Bearer " + issuerToken}, false},
		"the application's own, naming bak_ inside a word": {[]string{"Bearer mybak_abcdef"}, true},
		"an application's key as a Basic password": {
			[]string{"Basic " + base64.StdEncoding.EncodeToString([]byte("app:bak_"+strings.Repeat("Q", 43)))}, false},
		"an application's key as a Basic user": {
			[]string{"basic " + base64.StdEncoding.EncodeToString([]byte("bak_"+strings.Repeat("Q", 43)+":x"))}, false},
		"a Digest username beginning bak_": {[]string{`Digest username="bak_admin", realm="app", nonce="n"`}, true},
		"an application's key in an unpadded Basic": {[]string{"Basic " +
			base64.RawStdEncoding.EncodeToString([]byte("a:bak_"+strings.Repeat("A", 43)))}, false},
		"an application's key in a URL-safe Basic": {[]string{"Basic " + urlBasic}, false},
		"a trusted issuer's token as a Basic user": {
			[]string{"Basic " + base64.StdEncoding.EncodeToString([]byte(issuerToken+":x-oauth-basic"))}, false},
		"a whole key after a semicolon":             {[]string{"Custom a;bak_" + strings.Repeat("A", 43)}, false},
		"a whole key after a token's own character": {[]string{`Digest realm="x/abak_` + strings.Repeat("A", 43) + `"`}, false},
		"the application's JWT holding bak_ mid-signature": {[]string{"Bearer eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ1In0." +
			strings.Repeat("Zq", 20) + "Kbak_" + strings.Repeat("x9", 30)}, true},
		"a Basic user the application named bak_admin": {
			[]string{"Basic " + base64.StdEncoding.EncodeToString([]byte("bak_admin:secret"))}, true},
		"a trusted issuer's token folded before a space": {[]string{"Bearer app-token-123, " + issuerToken + " , Basic eA=="}, false},
		"a whole key as a quoted parameter":              {[]string{`Digest username="bak_` + strings.Repeat("A", 43) + `"`}, false},
		"a trusted issuer's token under another scheme":  {[]string{"DPoP " + issuerToken}, false},
		// AN ISSUER'S TOKEN IS THE EDGE'S BY ITS AUDIENCE (ADR-045): one for the edge's
		// own audience is dropped, one whose audience cannot be read is too, and one
		// for the application's own client reaches its guest.
		"a trusted issuer's token for the edge's audience": {[]string{"Bearer " +
			unsignedToken(`{"iss":"https://idp.example.com","aud":"billet-edge"}`)}, false},
		"a trusted issuer's token naming the edge among its audiences": {[]string{"Bearer " +
			unsignedToken(`{"iss":"https://idp.example.com","aud":["app","billet-edge"]}`)}, false},
		"the application's own token from the same issuer": {[]string{"Bearer " +
			unsignedToken(`{"iss":"https://idp.example.com","aud":"the-application"}`)}, true},
		"the application's own token, among its audiences": {[]string{"Bearer " +
			unsignedToken(`{"iss":"https://idp.example.com","aud":["the-application","its-api"]}`)}, true},
		"a trusted issuer's token folded with no scheme": {[]string{"Bearer app-token-123, " + issuerToken}, false},
		"a billet token in a second field":               {[]string{"Bearer app-token-123", "Bearer bat_abcdef"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			// ANOTHER PROXY'S ASSERTION a configured issuer reads, before anything is served.
			pr.srv.opts.Issuers = append(slices.Clone(pr.srv.opts.Issuers), Issuer{Route: "iap",
				Verifier: pr.issuer, Assertion: &AssertionSource{Header: "X-Goog-Iap-Jwt-Assertion",
					Cookie: "GCP_IAP_UID"}})
			b := pr.signIn()
			cookie := pr.openPreview(b)

			got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/x", func(req *http.Request) {
				req.AddCookie(cookie)
				req.AddCookie(&http.Cookie{Name: "__Host-billet-session", Value: b.session})
				req.AddCookie(&http.Cookie{Name: "__Host-billet-csrf", Value: b.csrf})
				req.AddCookie(&http.Cookie{Name: "billet-signin", Value: "x"})
				req.AddCookie(&http.Cookie{Name: "CF_Authorization", Value: "cf"})
				req.AddCookie(&http.Cookie{Name: "app", Value: "mine"})
				req.AddCookie(&http.Cookie{Name: "CF_AppSession", Value: "cf"})
				req.AddCookie(&http.Cookie{Name: "__Host-billet-preview-handoff", Value: "h"})
				req.AddCookie(&http.Cookie{Name: "__Host-billet-preview-handoff-0123456789abcdef", Value: "h"})
				req.Header.Set("Cf-Access-Jwt-Assertion", "jwt")
				req.Header.Set("Cf-Access-Client-Id", "id")
				req.Header.Set("Cf-Access-Client-Secret", "secret")
				req.Header.Set("Cf-Access-Token", "token")
				req.Header.Set("X-Billet-Csrf", b.csrf)
				req.Header.Set("X-Forwarded-User", "someone-else")
				req.Header.Set("X-Forwarded-Proto", "http")
				req.Header.Set("Forwarded", "for=6.6.6.6")
				// A KEY IN ANY OTHER FIELD, as a client's X-Api-Key or a hop's copy of the
				// original Authorization, and in a cookie of its own.
				req.Header.Set("X-Api-Key", wholeKey)
				req.Header.Set("X-Original-Authorization", "Bearer bat_"+strings.Repeat("Z", 43))
				req.Header.Set("X-App-Key", "mine-123")
				// ANOTHER PROXY'S ASSERTION, which a configured issuer reads, is the
				// edge's: its header and its cookie.
				req.Header.Set("X-Goog-Iap-Jwt-Assertion", "iap-jwt")
				req.AddCookie(&http.Cookie{Name: "GCP_IAP_UID", Value: "iap"})
				// A TOKEN OF A TRUSTED ISSUER'S IN A FIELD OR A COOKIE OF THE APPLICATION'S
				// OWN is the application's: one signed in at the same identity provider
				// keeps its own token so (#1118 designs what a front proxy's copy needs).
				req.Header.Set("X-App-Id-Token", issuerToken)
				req.AddCookie(&http.Cookie{Name: "idp_token", Value: issuerToken})
				// A COPY OF AN AUTHORIZATION IS READ AS ONE: Basic and a trusted issuer's
				// token included, and an ordinary credential of the application's forwarded.
				req.Header.Set("X-Upstream-Authorization", "Basic "+base64.StdEncoding.EncodeToString(
					[]byte("app:"+wholeKey)))
				req.Header.Set("X-Copied-Authorization", "Bearer "+issuerToken)
				req.Header.Set("X-Client-Authorization", "Bearer app-token-123")
				req.AddCookie(&http.Cookie{Name: "stolen", Value: wholeKey})
				// A LIVE VIEW'S TOKEN, as its viewer offers it in the WebSocket's subprotocols.
				req.Header.Set("Sec-WebSocket-Protocol", "billet.live-view.v1, billet.token.blv_"+strings.Repeat("V", 43))
				req.RemoteAddr = "192.0.2.7:4321"

				for _, v := range tc.authorization {
					req.Header.Add("Authorization", v)
				}
			})
			if got.Code != http.StatusOK {
				t.Fatalf("the preview answered %d %q", got.Code, got.Body)
			}

			sent := pr.guest.last()

			if c := strings.Join(sent.Header.Values("Cookie"), "; "); c != "app=mine; idp_token="+issuerToken {
				t.Errorf("the guest was sent the cookies %q, want the application's alone", c)
			}
			if sent.Header.Get("X-App-Id-Token") != issuerToken {
				t.Errorf("the application's own token from a trusted issuer was not forwarded: %q",
					sent.Header.Get("X-App-Id-Token"))
			}

			for _, h := range []string{"Cf-Access-Jwt-Assertion", "Cf-Access-Client-Id", "Cf-Access-Client-Secret",
				"Cf-Access-Token", "X-Billet-Csrf", "X-Forwarded-User", "Forwarded", "X-Api-Key",
				"X-Original-Authorization", "X-Upstream-Authorization", "X-Copied-Authorization",
				"X-Goog-Iap-Jwt-Assertion", "Sec-WebSocket-Protocol"} {
				if sent.Header.Get(h) != "" {
					t.Errorf("the guest was sent %s", h)
				}
			}
			if sent.Header.Get("X-Client-Authorization") != "Bearer app-token-123" {
				t.Errorf("the application's own copied credential was not forwarded: %q",
					sent.Header.Get("X-Client-Authorization"))
			}
			if sent.Header.Get("X-App-Key") != "mine-123" {
				t.Errorf("the application's own key field was not forwarded: %q", sent.Header.Get("X-App-Key"))
			}

			auth := sent.Header.Values("Authorization")
			if tc.forwarded != (strings.Join(auth, "|") == strings.Join(tc.authorization, "|")) ||
				(!tc.forwarded && len(auth) != 0) {
				t.Errorf("the guest was sent Authorization %q; forwarded should be %t", auth, tc.forwarded)
			}

			if xff := sent.Header.Get("X-Forwarded-For"); xff != "192.0.2.7" {
				t.Errorf("the guest was sent X-Forwarded-For %q, want the browser's address alone", xff)
			}

			if proto := sent.Header.Get("X-Forwarded-Proto"); proto != "https" {
				t.Errorf("the guest was sent X-Forwarded-Proto %q, want the preview origin's https", proto)
			}

			if sent.Header.Get("X-Forwarded-Host") != previewHostOf(3000, aWorkspace) {
				t.Errorf("the guest was sent X-Forwarded-Host %q", sent.Header.Get("X-Forwarded-Host"))
			}
		})
	}
}

// unsignedToken is a JWT-shaped token with payload as its claims, which the edge reads
// the issuer of without verifying.
func unsignedToken(payload string) string {
	enc := base64.RawURLEncoding

	return enc.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + enc.EncodeToString([]byte(payload)) + ".sig"
}

// A PREVIEW'S STREAM ENDS WITH ITS AUTHORISATION AND WITH ITS BINDING: a revocation of the
// parent session, and the workspace moving to another compute, each end a response still
// streaming; after a move the next request is authorised and bound again.
func TestAPreviewsStreamEndsWithItsSessionAndItsBinding(t *testing.T) {
	t.Parallel()

	for name, end := range map[string]func(pr *previewRig){
		"revoked": func(pr *previewRig) { pr.srv.drop(pr.store.only().ID) },
		"moved":   func(pr *previewRig) { pr.source.moved() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			cookie := pr.openPreview(pr.signIn())

			streaming := make(chan struct{})
			pr.source.setGuest(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.WriteHeader(http.StatusOK)

				if err := http.NewResponseController(w).Flush(); err != nil {
					return
				}

				close(streaming)
				<-req.Context().Done()
			}))

			served := make(chan int, 1)

			go func() {
				served <- pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/events",
					func(req *http.Request) { req.AddCookie(cookie) }).Code
			}()

			select {
			case <-streaming:
			case <-time.After(10 * time.Second):
				t.Fatal("the guest never began streaming")
			}

			end(pr)

			select {
			case <-served:
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: a preview's stream went on", name)
			}

			if name != "moved" {
				return
			}

			// BOUND AGAIN: the next request reads the workspace again.
			before := pr.source.readCount()
			pr.source.setGuest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "after the move") //nolint:errcheck // the test reads what came back
			}))

			got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/",
				func(req *http.Request) { req.AddCookie(cookie) })
			if got.Code != http.StatusOK || got.Body.String() != "after the move" || pr.source.readCount() == before {
				t.Fatalf("after a move the preview answered %d %q having read the workspace %d more times",
					got.Code, got.Body, pr.source.readCount()-before)
			}
		})
	}
}

// A REVOKED SESSION'S PREVIEW IS SENT TO BE AUTHORISED AGAIN, its cookie cleared.
func TestARevokedSessionsPreviewIsAuthorisedAgain(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	cookie := pr.openPreview(pr.signIn())

	if _, err := pr.store.End(t.Context(), pr.store.only().ID, EndRevoked, "a test"); err != nil {
		t.Fatal(err)
	}

	got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/", func(req *http.Request) { req.AddCookie(cookie) })
	if got.Code != http.StatusSeeOther || !strings.HasPrefix(got.Header().Get("Location"), origin+"/previews/authorize") {
		t.Fatalf("a revoked session's preview answered %d to %q, want to be authorised again", got.Code,
			got.Header().Get("Location"))
	}

	if c := cookiesOf(got)["__Host-billet-preview"]; c == nil || c.MaxAge >= 0 {
		t.Errorf("the revoked preview's cookie was left: %+v", c)
	}
}

// WHAT IS NOT A NAVIGATION IS REFUSED, NOT REDIRECTED; A BEARER TOKEN AUTHORISES NO
// PREVIEW; AND A PERSON WITH NO SESSION IS SENT TO SIGN IN AND BACK.
func TestAPreviewIsOpenedOnlyByASignedInNavigation(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	host := previewHostOf(3000, aWorkspace)

	if got := pr.at(http.MethodPost, host, "/api", nil); got.Code != http.StatusUnauthorized {
		t.Errorf("a POST with no preview session answered %d, want 401", got.Code)
	}

	authorize := "/previews/authorize?" + url.Values{"host": {host}, "proof": {aProof}}.Encode()

	bearer := pr.do(http.MethodGet, authorize, func(req *http.Request) { req.Header.Set("Authorization", "Bearer x") })
	if bearer.Code != http.StatusUnauthorized {
		t.Errorf("authorize with a bearer token answered %d, want 401", bearer.Code)
	}

	anon := pr.do(http.MethodGet, authorize, nil)
	if loc := anon.Header().Get("Location"); anon.Code != http.StatusSeeOther ||
		!strings.HasPrefix(loc, "/auth/github/start?") || mustQuery(t, loc).Get("return") != authorize {
		t.Errorf("authorize with no session answered %d to %q, want sign-in returning to it", anon.Code, loc)
	}

	if got := pr.do(http.MethodGet, "/previews/authorize?host=billet.example.com&proof="+aProof, nil); got.Code != http.StatusBadRequest {
		t.Errorf("authorize for a host that is no preview's answered %d, want 400", got.Code)
	}

	// A HAND-OFF NO BROWSER BEGAN IS NONE: without the hash of a secret the preview set, the
	// control plane mints no code.
	for _, proof := range []string{"", "x", strings.Repeat("A", 64)} {
		q := url.Values{"host": {host}}
		if proof != "" {
			q.Set("proof", proof)
		}

		if got := pr.do(http.MethodGet, "/previews/authorize?"+q.Encode(), pr.signIn().send); got.Code != http.StatusBadRequest {
			t.Errorf("authorize with the proof %q answered %d, want 400", proof, got.Code)
		}
	}
}

// THE NAME A CONNECTION WAS MADE FOR IS THE NAME ITS REQUEST IS FOR: a request for one
// preview on a TLS connection made for another is refused before anything else.
func TestAPreviewOnAConnectionForAnotherNameIsRefused(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)

	got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/", func(req *http.Request) {
		req.TLS = &tls.ConnectionState{ServerName: "billet.example.com"}
	})
	if got.Code != http.StatusMisdirectedRequest {
		t.Fatalf("a preview on another name's connection answered %d, want 421", got.Code)
	}

	if pr.source.readCount() != 0 {
		t.Error("the workspace was read for a misdirected request")
	}
}

// A PREVIEW'S HOST REACHES ONLY ITS GUEST, AND ITS COOKIE ONLY ITS PREVIEW: the control
// plane's routes are not served on it, and the preview cookie authenticates nothing on
// the control plane's origin.
func TestAPreviewHostIsNeverTheControlPlanes(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	cookie := pr.openPreview(pr.signIn())

	got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/api/v1/whoami",
		func(req *http.Request) { req.AddCookie(cookie) })
	if got.Code != http.StatusOK || got.Body.String() != "guest /api/v1/whoami" {
		t.Errorf("the control plane's route on a preview host answered %d %q, want the guest's", got.Code, got.Body)
	}

	api := pr.do(http.MethodGet, "/api/v1/whoami", func(req *http.Request) { req.AddCookie(cookie) })
	if api.Code != http.StatusUnauthorized {
		t.Errorf("the preview cookie on the control plane's origin answered %d, want 401", api.Code)
	}
}

// A HAND-OFF CODE IS REDEEMED ONLY BY THE BROWSER THAT BEGAN IT: a code a guest's script
// or service worker saw in the URL redeems nothing in a browser without the hand-off
// secret the preview set, or with another hand-off's.
func TestAHandOffCodeIsRedeemedOnlyByTheBrowserThatAskedForIt(t *testing.T) {
	t.Parallel()

	for name, cookie := range map[string]func(own *http.Cookie) *http.Cookie{
		"no hand-off cookie": func(*http.Cookie) *http.Cookie { return nil },
		"another hand-off's": func(own *http.Cookie) *http.Cookie {
			// ANOTHER SECRET, never the same one by chance: its first character changed.
			first := "x"
			if own.Value[0] == 'x' {
				first = "y"
			}

			return &http.Cookie{Name: own.Name, Value: first + own.Value[1:]}
		},
		"the session's, not hers": func(*http.Cookie) *http.Cookie { return &http.Cookie{Name: "__Host-billet-session", Value: "s"} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			host := previewHostOf(3000, aWorkspace)
			own, back := pr.handOff(pr.signIn(), host)

			got := pr.at(http.MethodGet, host, back.RequestURI(), func(req *http.Request) {
				if c := cookie(own); c != nil {
					req.AddCookie(c)
				}
			})
			if got.Code != http.StatusForbidden || cookiesOf(got)["__Host-billet-preview"] != nil {
				t.Fatalf("%s: the redemption answered %d and set %v, want a refusal and no session", name, got.Code,
					cookiesOf(got))
			}

			// SPENT: the browser that began it cannot redeem it after another tried.
			if again := pr.at(http.MethodGet, host, back.RequestURI(),
				func(req *http.Request) { req.AddCookie(own) }); again.Code != http.StatusForbidden {
				t.Errorf("%s: the code was redeemed after a refused attempt: %d", name, again.Code)
			}
		})
	}
}

// A PREVIEW COOKIE IS ITS HOST'S ALONE: presented on another preview's host it opens
// nothing there, and the browser is sent to be authorised for that one.
func TestAPreviewCookieOpensOnlyItsOwnHost(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	pr.source.targets[aWorkspace] = PreviewTarget{Workspace: aWorkspace, Repository: "acme/api", OwnerID: 1001,
		Compute: "c1", Ports: []uint16{3000, 3001}}
	cookie := pr.openPreview(pr.signIn())

	got := pr.at(http.MethodGet, previewHostOf(3001, aWorkspace), "/", func(req *http.Request) { req.AddCookie(cookie) })
	if got.Code != http.StatusSeeOther || !strings.HasPrefix(got.Header().Get("Location"), origin+"/previews/authorize") ||
		pr.guest.last() != nil {
		t.Fatalf("another port's preview with this cookie answered %d to %q, want to be authorised", got.Code,
			got.Header().Get("Location"))
	}
}

// NO PREVIEW IS KEPT IN A SHARED CACHE: the guest's answer and the edge's own on a preview
// origin each forbid storing it.
func TestAPreviewIsNeverStoredByACache(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	cookie := pr.openPreview(pr.signIn())
	host := previewHostOf(3000, aWorkspace)

	pr.source.setGuest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=31536000")
		w.Header().Set("CDN-Cache-Control", "max-age=31536000")
		w.Header().Set("Cloudflare-Cdn-Cache-Control", "max-age=31536000")
		w.Header().Set("Surrogate-Control", "max-age=31536000")
		w.Header().Set("X-Accel-Expires", "31536000")
		_, _ = io.WriteString(w, "cacheable") //nolint:errcheck // the test reads what came back
	}))

	got := pr.at(http.MethodGet, host, "/", func(req *http.Request) { req.AddCookie(cookie) })
	if cc := got.Header().Get("Cache-Control"); got.Code != http.StatusOK || cc != "private, no-store" {
		t.Errorf("the guest's answer went out %d with Cache-Control %q", got.Code, cc)
	}

	for _, name := range []string{"CDN-Cache-Control", "Cloudflare-CDN-Cache-Control", "Surrogate-Control", "X-Accel-Expires"} {
		if v := got.Header().Get(name); v != "" {
			t.Errorf("the guest's %s %q reached a shared cache", name, v)
		}
	}

	if cc := pr.at(http.MethodGet, host, "/", nil).Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Errorf("the edge's redirect on a preview origin went out with Cache-Control %q", cc)
	}
}

// A PREVIEW IS DRIVEN ONLY FROM ITS OWN WORKSPACE: another workspace's preview, a sibling on
// one site, is refused for anything it sends, and a WebSocket only from its own workspace.
func TestAPreviewIsNotDrivenFromAnotherWorkspace(t *testing.T) {
	t.Parallel()

	other := strings.Repeat("b", 32)

	for name, tc := range map[string]struct {
		origins []string
		upgrade bool
		served  bool
	}{
		"no origin":                      {served: true},
		"its own origin":                 {origins: []string{"https://" + previewHostOf(3000, aWorkspace)}, upgrade: true, served: true},
		"its workspace's other port":     {origins: []string{"https://" + previewHostOf(5173, aWorkspace)}, upgrade: true, served: true},
		"another workspace's preview":    {origins: []string{"https://" + previewHostOf(3000, other)}},
		"a name under the domain":        {origins: []string{"https://evil." + previewDomain}},
		"its own host on another scheme": {origins: []string{"http://" + previewHostOf(3000, aWorkspace)}, upgrade: true},
		"another site's form":            {origins: []string{"https://elsewhere.example"}},
		"a host beside the domain":       {origins: []string{"https://www.example-preview.net"}},
		"an opaque origin's form":        {origins: []string{"null"}},
		"another site's WebSocket":       {origins: []string{"https://elsewhere.example"}, upgrade: true},
		"an opaque origin's WebSocket":   {origins: []string{"null"}, upgrade: true},
		"two origins":                    {origins: []string{"https://" + previewHostOf(3000, aWorkspace), "https://elsewhere.example"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			cookie := pr.openPreview(pr.signIn())

			got := pr.at(http.MethodPost, previewHostOf(3000, aWorkspace), "/act", func(req *http.Request) {
				req.AddCookie(cookie)

				for _, o := range tc.origins {
					req.Header.Add("Origin", o)
				}

				if tc.upgrade {
					req.Header.Set("Connection", "Upgrade")
					req.Header.Set("Upgrade", "websocket")
				}
			})

			if reached := pr.guest.last() != nil; reached != tc.served {
				t.Fatalf("%s: the guest was reached %t, want %t (answered %d)", name, reached, tc.served, got.Code)
			}

			if !tc.served && got.Code != http.StatusForbidden {
				t.Errorf("%s: answered %d, want 403", name, got.Code)
			}
		})
	}
}

// THE PREVIEW DOMAIN IS RESERVED WHOLE: a name under it that is no preview's, or a
// connection made for a preview carrying the control plane's host, never reaches the
// control plane's routes.
func TestThePreviewDomainServesNothingButPreviews(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)

	for _, host := range []string{"evil." + previewDomain, previewDomain, "p03000-" + aWorkspace + "." + previewDomain} {
		got := pr.at(http.MethodGet, host, "/auth/github/start", nil)
		if got.Code != http.StatusNotFound {
			t.Errorf("%s answered %d for the control plane's route, want 404", host, got.Code)
		}
	}

	got := pr.at(http.MethodGet, "billet.example.com", "/healthz", func(req *http.Request) {
		req.TLS = &tls.ConnectionState{ServerName: previewHostOf(3000, aWorkspace)}
	})
	if got.Code != http.StatusMisdirectedRequest {
		t.Errorf("the control plane's host on a preview's connection answered %d, want 421", got.Code)
	}
}

// A PREVIEW AT ITS LIMIT ASKS NOTHING: a session with as many requests open as it may, and
// an edge serving as many as it may, each refuse before the parent session or the
// workspace is read.
func TestAPreviewAtItsLimitReadsNothing(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		fill func(pr *previewRig)
		want int
	}{
		"its session's": {func(pr *previewRig) {
			for _, ps := range pr.srv.previews.sessions {
				for range previewStreams {
					ps.slots <- struct{}{}
				}
			}
		}, http.StatusTooManyRequests},
		"every preview's": {func(pr *previewRig) {
			for range previewStreamsAll {
				pr.srv.previews.slots <- struct{}{}
			}
		}, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			cookie := pr.openPreview(pr.signIn())
			tc.fill(pr)

			reads, sessionReads := pr.source.readCount(), pr.store.reads()

			got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/", func(req *http.Request) { req.AddCookie(cookie) })
			if got.Code != tc.want || pr.source.readCount() != reads || pr.store.reads() != sessionReads {
				t.Fatalf("%s: answered %d having read the workspace %d and the session %d more times, want %d and none",
					name, got.Code, pr.source.readCount()-reads, pr.store.reads()-sessionReads, tc.want)
			}
		})
	}
}

// AN OPEN STREAM ENDS WHEN ITS PARENT SESSION DOES, at the next recheck, with no request
// and no watch to say so.
func TestAnOpenPreviewIsAuthorisedAgainWhileItStreams(t *testing.T) {
	t.Parallel()

	pr := newPreviewRigRechecking(t, 20*time.Millisecond)
	cookie := pr.openPreview(pr.signIn())

	streaming := make(chan struct{})
	pr.source.setGuest(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusOK)

		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}

		close(streaming)
		<-req.Context().Done()
	}))

	served := make(chan struct{})

	go func() {
		defer close(served)

		pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/events", func(req *http.Request) { req.AddCookie(cookie) })
	}()

	select {
	case <-streaming:
	case <-time.After(10 * time.Second):
		t.Fatal("the guest never began streaming")
	}

	// THE LEDGER ALONE SAYS IT ENDED: the edge's own record of it is left standing.
	if _, err := pr.store.End(t.Context(), pr.store.only().ID, EndRevoked, "a test"); err != nil {
		t.Fatal(err)
	}

	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("a preview's stream outlived its parent session")
	}
}

// A REVOCATION, AND A MOVE, EACH END A RESPONSE TO A BROWSER THAT STOPPED READING: the
// write blocked on the browser is interrupted, so the request gives back what it held.
func TestAnEndedPreviewEndsAWriteToABrowserThatStoppedReading(t *testing.T) {
	t.Parallel()

	for name, end := range map[string]func(pr *previewRig){
		"revoked": func(pr *previewRig) { pr.srv.drop(pr.store.only().ID) },
		"moved":   func(pr *previewRig) { pr.source.moved() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			cookie := pr.openPreview(pr.signIn())

			pr.source.setGuest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				chunk := make([]byte, 64<<10)

				for {
					if _, err := w.Write(chunk); err != nil {
						return
					}
				}
			}))

			returned := make(chan any, 1)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				defer func() { returned <- recover() }()

				pr.h.ServeHTTP(w, req)
			}))
			stalls := &stallingListener{Listener: srv.Listener, blocked: make(chan struct{})}
			srv.Listener = stalls
			srv.Start()
			t.Cleanup(srv.Close)

			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			if _, err := io.WriteString(conn, "GET /flood HTTP/1.1\r\nHost: "+previewHostOf(3000, aWorkspace)+
				"\r\nCookie: "+cookie.Name+"="+cookie.Value+"\r\n\r\n"); err != nil {
				t.Fatal(err)
			}

			select {
			case <-stalls.blocked:
			case <-time.After(10 * time.Second):
				t.Fatal("the response never reached the browser that stopped reading")
			}

			end(pr)

			select {
			case p := <-returned:
				// AN INTERRUPTED COPY ABORTS THE HANDLER, as net/http means it to; any other
				// panic is a failure, not an end.
				if p != nil && p != http.ErrAbortHandler { //nolint:errorlint // ErrAbortHandler is panicked as itself
					t.Fatalf("%s: the handler panicked: %v", name, p)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: a preview went on writing to a browser that stopped reading", name)
			}
		})
	}
}

// stallingListener's connections stand for a browser that stops reading: past
// stallAfter bytes a write blocks as a full socket's does, until a deadline already past
// or a close ends it.
type stallingListener struct {
	net.Listener

	blocked chan struct{}
	once    sync.Once
}

const stallAfter = 256 << 10

func (l *stallingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}

	return &stallingConn{Conn: c, l: l, expired: make(chan struct{})}, nil
}

type stallingConn struct {
	net.Conn

	l       *stallingListener
	written atomic.Int64
	expired chan struct{}
	once    sync.Once
}

func (c *stallingConn) Write(p []byte) (int, error) {
	if c.written.Load() < stallAfter {
		n, err := c.Conn.Write(p)
		c.written.Add(int64(n))

		return n, err
	}

	c.l.once.Do(func() { close(c.l.blocked) })
	<-c.expired

	return 0, os.ErrDeadlineExceeded
}

func (c *stallingConn) expire(t time.Time) {
	if !t.IsZero() && !t.After(time.Now()) {
		c.once.Do(func() { close(c.expired) })
	}
}

func (c *stallingConn) SetWriteDeadline(t time.Time) error {
	c.expire(t)

	return c.Conn.SetWriteDeadline(t)
}

func (c *stallingConn) SetDeadline(t time.Time) error {
	c.expire(t)

	return c.Conn.SetDeadline(t)
}

func (c *stallingConn) Close() error {
	c.once.Do(func() { close(c.expired) })

	return c.Conn.Close()
}

// A GUEST THAT SWITCHES TO A PROTOCOL NOBODY ASKED FOR IS REFUSED, and the stream it was
// reached on closed rather than kept until the binding ends: another protocol, one that
// matches only by Unicode's folding, or more than one.
func TestAGuestsUnaskedProtocolSwitchIsRefused(t *testing.T) {
	t.Parallel()

	for name, upgrade := range map[string]string{
		"another protocol":        "Upgrade: other\r\n",
		"a Unicode look-alike":    "Upgrade: websoc\u212aet\r\n",
		"two protocols":           "Upgrade: websocket\r\nUpgrade: other\r\n",
		"a list of protocols":     "Upgrade: websocket, other\r\n",
		"not a token, both sides": "Upgrade: web\"socket\r\n",
		"an empty version":        "Upgrade: websocket/\r\n",
		"two slashes":             "Upgrade: websocket//13\r\n",
		"a slash alone":           "Upgrade: /\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			cookie := pr.openPreview(pr.signIn())

			pr.source.setGuest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				conn, rw, err := http.NewResponseController(w).Hijack()
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()

				if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\n" + upgrade +
					"\r\n"); err != nil {
					return
				}

				if err := rw.Flush(); err != nil {
					return
				}

				_, _ = io.Copy(io.Discard, conn) //nolint:errcheck // held until the edge closes it
			}))

			// BOTH SIDES NAME THE MALFORMED ONE where the test is of its grammar alone.
			asked := "websocket"
			for _, same := range []string{`web"socket`, "websocket/", "websocket//13", "/"} {
				if strings.Contains(upgrade, "Upgrade: "+same+"\r\n") {
					asked = same
				}
			}

			got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/ws", func(req *http.Request) {
				req.AddCookie(cookie)
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", asked)
			})
			if got.Code != http.StatusBadGateway {
				t.Fatalf("%s: answered %d, want 502", name, got.Code)
			}

			if pr.source.closes() != pr.source.dialCount() {
				t.Errorf("%s: the edge closed %d of the %d streams it opened", name, pr.source.closes(),
					pr.source.dialCount())
			}
		})
	}
}

// A GUEST'S HEADERS ARE BOUNDED: an answer whose headers are larger than the edge reads
// is refused, not held.
func TestAGuestsHeadersAreBounded(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	cookie := pr.openPreview(pr.signIn())

	pr.source.setGuest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Huge", strings.Repeat("a", previewHeaderBytes+1))
		w.WriteHeader(http.StatusOK)
	}))

	if got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/", func(req *http.Request) {
		req.AddCookie(cookie)
	}); got.Code != http.StatusBadGateway {
		t.Fatalf("a guest's oversized headers answered %d, want 502", got.Code)
	}
}

// EVERY PREVIEW REQUEST MARKS ITS WORKSPACE USED, connections reused or not.
func TestEveryPreviewRequestMarksItsWorkspaceUsed(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	cookie := pr.openPreview(pr.signIn())

	for range 3 {
		pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/", func(req *http.Request) { req.AddCookie(cookie) })
	}

	if pr.source.useCount() != 3 || pr.source.dialCount() != 1 {
		t.Fatalf("three requests over %d connections marked the workspace used %d times", pr.source.dialCount(),
			pr.source.useCount())
	}
}

// WHAT A PREVIEW HOLDS IS BOUNDED AND REAPED: a parent session holds one preview session
// per host, opening it again replaces and ends the last; codes and sessions past their life
// are forgotten and their streams ended; an idle binding is closed and bound again on use;
// and a session ended for good binds nothing again.
func TestWhatAPreviewHoldsIsBoundedAndReaped(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	b := pr.signIn()
	first := pr.openPreview(b)
	host := previewHostOf(3000, aWorkspace)

	pr.at(http.MethodGet, host, "/", func(req *http.Request) { req.AddCookie(first) })

	var old *previewSession
	for _, ps := range pr.srv.previews.sessions {
		old = ps
	}

	second := pr.openPreview(b)

	if len(pr.srv.previews.sessions) != 1 || !old.ended {
		t.Fatalf("opening a preview again left %d sessions, the first ended %t", len(pr.srv.previews.sessions), old.ended)
	}

	if got := pr.at(http.MethodGet, host, "/", func(req *http.Request) { req.AddCookie(first) }); got.Code != http.StatusSeeOther {
		t.Errorf("a replaced preview cookie answered %d, want to be authorised again", got.Code)
	}

	// IDLE: the binding is closed, and bound again on the next request.
	pr.at(http.MethodGet, host, "/", func(req *http.Request) { req.AddCookie(second) })

	var ps *previewSession
	for _, held := range pr.srv.previews.sessions {
		ps = held
	}

	pr.clock.advance(previewIdle)
	pr.srv.reapPreviews(pr.clock.Now())

	if ps.binding != nil {
		t.Fatal("a binding nothing used for previewIdle was kept")
	}

	reads := pr.source.readCount()
	if got := pr.at(http.MethodGet, host, "/", func(req *http.Request) { req.AddCookie(second) }); got.Code != http.StatusOK ||
		pr.source.readCount() == reads {
		t.Fatalf("after its binding idled, the preview answered %d without reading the workspace again", got.Code)
	}

	// EXPIRED: forgotten, and its binding ended.
	ps.mu.Lock()
	life := ps.binding.life
	ps.expires = pr.clock.Now()
	ps.mu.Unlock()

	pr.srv.reapPreviews(pr.clock.Now())

	if len(pr.srv.previews.sessions) != 0 {
		t.Fatalf("an expired preview session was kept: %d held", len(pr.srv.previews.sessions))
	}

	ps.mu.Lock()
	ended, binding := ps.ended, ps.binding
	ps.mu.Unlock()

	if life.Err() == nil || !ended || binding != nil {
		t.Fatalf("an expired preview session's binding was not ended: life %v, ended %t", life.Err(), ended)
	}

	if b, status := pr.srv.bindPreview(t.Context(), ps, nil, 3000, aWorkspace); b != nil ||
		status != http.StatusUnauthorized {
		t.Errorf("an ended preview session was bound again: %v, %d", b, status)
	}

	// A PARENT'S CODES ARE BOUNDED.
	for i := range previewPerParent {
		if !issueCode(pr.srv, strconv.Itoa(i), &previewCode{parentHash: "p", expires: pr.clock.Now().Add(time.Minute)}) {
			t.Fatalf("code %d of a parent's %d was refused", i, previewPerParent)
		}
	}

	if issueCode(pr.srv, "one more", &previewCode{parentHash: "p", expires: pr.clock.Now().Add(time.Minute)}) {
		t.Error("a parent held more hand-off codes than it may")
	}

	if !issueCode(pr.srv, "another's", &previewCode{parentHash: "q", expires: pr.clock.Now().Add(time.Minute)}) {
		t.Error("one parent's codes refused another's")
	}
}

// A GRANT THAT ENDS WHILE ITS PREVIEW IS BEING BOUND SENDS THE GUEST NOTHING: the request
// is refused, never sent and then cancelled.
func TestAGrantEndedWhileBindingSendsTheGuestNothing(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	cookie := pr.openPreview(pr.signIn())

	pr.source.onTarget = func() { pr.srv.drop(pr.store.only().ID) }

	got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/", func(req *http.Request) { req.AddCookie(cookie) })
	if got.Code != http.StatusUnauthorized || pr.guest.last() != nil || pr.source.dialCount() != 0 {
		t.Fatalf("a grant ended while binding answered %d having dialled the guest %d times", got.Code, pr.source.dialCount())
	}
}

// A REVOCATION ENDS A WEBSOCKET WHOSE BROWSER STOPPED READING: the connection the upgrade
// took over is closed, so the copy blocked on it ends.
func TestARevokedPreviewEndsAWebSocketWhoseBrowserStoppedReading(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	cookie := pr.openPreview(pr.signIn())

	pr.source.setGuest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()

		if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\n" +
			"Upgrade: websocket\r\n\r\n"); err != nil {
			return
		}

		chunk := make([]byte, 64<<10)

		for {
			if _, err := rw.Write(chunk); err != nil {
				return
			}

			if err := rw.Flush(); err != nil {
				return
			}
		}
	}))

	returned := make(chan any, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer func() { returned <- recover() }()

		pr.h.ServeHTTP(w, req)
	}))
	stalls := &stallingListener{Listener: srv.Listener, blocked: make(chan struct{})}
	srv.Listener = stalls
	srv.Start()
	t.Cleanup(srv.Close)

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	if _, err := io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: "+previewHostOf(3000, aWorkspace)+
		"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nCookie: "+cookie.Name+"="+cookie.Value+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}

	select {
	case <-stalls.blocked:
	case <-time.After(10 * time.Second):
		t.Fatal("the WebSocket never reached the browser that stopped reading")
	}

	pr.srv.drop(pr.store.only().ID)

	select {
	case p := <-returned:
		if p != nil && p != http.ErrAbortHandler { //nolint:errorlint // ErrAbortHandler is panicked as itself
			t.Fatalf("the handler panicked: %v", p)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a revoked preview's WebSocket went on writing to a browser that stopped reading")
	}
}

// NO SERVICE WORKER RUNS ON A PREVIEW ORIGIN, and the hand-off is opened in no window a
// preview can read: a worker would see every navigation, a hand-off code among them, and
// a popup or a frame the code's URL. Together with the hand-off's cookie, the code is
// seen only by the browser and the edge, whoever chose the proof it is bound to.
func TestAHandOffCodeIsSeenByNoPreviewScript(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	b := pr.signIn()
	cookie := pr.openPreview(b)

	sw := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/sw.js", func(req *http.Request) {
		req.AddCookie(cookie)
		req.Header.Set("Service-Worker", "script")
	})
	if sw.Code != http.StatusForbidden || pr.guest.last() != nil {
		t.Errorf("a service worker's script was fetched: %d", sw.Code)
	}

	auth := pr.do(http.MethodGet, "/previews/authorize?"+url.Values{"host": {previewHostOf(3000, aWorkspace)},
		"proof": {aProof}}.Encode(), b.send)
	if auth.Header().Get("Cross-Origin-Opener-Policy") != "same-origin" ||
		!strings.Contains(auth.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Errorf("the hand-off can be opened in a window a preview reads: %v", auth.Header())
	}
}

// A HAND-OFF BEGINS ONLY WITH A NAVIGATION, AND TWO IN FLIGHT ARE TWO: a page's subresource
// begins none, and redeeming one leaves the other's cookie, which still redeems.
func TestHandOffsAreNavigationsEachOfItsOwn(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	b := pr.signIn()
	host := previewHostOf(3000, aWorkspace)

	image := pr.at(http.MethodGet, host, "/logo.png", func(req *http.Request) { req.Header.Set("Sec-Fetch-Mode", "no-cors") })
	if image.Code != http.StatusUnauthorized || handoffOf(image) != nil {
		t.Errorf("a subresource began a hand-off: %d, %v", image.Code, cookiesOf(image))
	}

	first, firstBack := pr.handOff(b, host)
	second, secondBack := pr.handOff(b, host)

	if first == nil || second == nil || first.Name == second.Name {
		t.Fatalf("two hand-offs set the cookies %v and %v, want two of their own", first, second)
	}

	redeemed := pr.at(http.MethodGet, host, firstBack.RequestURI(), func(req *http.Request) {
		req.AddCookie(first)
		req.AddCookie(second)
	})
	if redeemed.Code != http.StatusSeeOther {
		t.Fatalf("the first hand-off answered %d", redeemed.Code)
	}

	if c := cookiesOf(redeemed)[second.Name]; c != nil {
		t.Errorf("redeeming one hand-off touched another's cookie: %+v", c)
	}

	if got := pr.at(http.MethodGet, host, secondBack.RequestURI(), func(req *http.Request) { req.AddCookie(second) }); got.Code != http.StatusSeeOther {
		t.Errorf("the second hand-off answered %d after the first was redeemed", got.Code)
	}
}

// A HAND-OFF IS BOUNDED BEFORE ANYTHING IS READ: a session holding as many codes as it may,
// and an edge authorising as many as it may, each refuse without reading the workspace.
func TestAHandOffAtItsLimitReadsNothing(t *testing.T) {
	t.Parallel()

	for name, fill := range map[string]func(pr *previewRig, b signedIn){
		"this session's": func(pr *previewRig, b signedIn) {
			parent := webauth.Secret(b.session).Hash()
			for i := range previewPerParent {
				issueCode(pr.srv, strconv.Itoa(i), &previewCode{parentHash: parent, expires: pr.clock.Now().Add(time.Minute)})
			}
		},
		"every session's": func(pr *previewRig, _ signedIn) {
			for range previewAuthorizing {
				pr.srv.previews.authorizing <- struct{}{}
			}
		},
		"the store's, its last place in flight": func(pr *previewRig, _ signedIn) {
			pr.srv.previews.mu.Lock()
			for i := range previewHeld - 1 {
				pr.srv.previews.codes[strconv.Itoa(i)] = &previewCode{parentHash: "another " + strconv.Itoa(i)}
			}
			pr.srv.previews.mu.Unlock()

			if !pr.srv.reserveHandOff("one more") {
				pr.t.Fatal("the store's last place was refused")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			b := pr.signIn()
			fill(pr, b)

			sessionReads := pr.store.reads()

			got := pr.do(http.MethodGet, "/previews/authorize?"+url.Values{"host": {previewHostOf(3000, aWorkspace)},
				"proof": {aProof}}.Encode(), b.send)
			if got.Code != http.StatusServiceUnavailable || pr.source.readCount() != 0 || pr.store.reads() != sessionReads {
				t.Fatalf("%s: answered %d having read the workspace %d times and the session %d", name, got.Code,
					pr.source.readCount(), pr.store.reads()-sessionReads)
			}
		})
	}
}

// HAND-OFFS BEING AUTHORISED COUNT AGAINST THEIR SESSION'S BOUND, before any has read
// anything, and give their places back when they end.
func TestHandOffsInFlightCountAgainstTheirSession(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)

	for i := range previewPerParent {
		if !pr.srv.reserveHandOff("p") {
			t.Fatalf("hand-off %d of a session's %d was refused", i, previewPerParent)
		}
	}

	if pr.srv.reserveHandOff("p") {
		t.Error("a session reserved more hand-offs than it may")
	}

	if !pr.srv.reserveHandOff("q") {
		t.Error("one session's hand-offs refused another's")
	}

	pr.srv.releaseHandOff("p")

	if !pr.srv.reserveHandOff("p") {
		t.Error("a hand-off given back kept its place")
	}
}

// A BINDING WATCHES THE ONE PORT ITS PREVIEW SERVES, not every port its workspace offers.
func TestABindingWatchesItsOwnPort(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	pr.source.targets[aWorkspace] = PreviewTarget{Workspace: aWorkspace, Repository: "acme/api", OwnerID: 1001,
		Compute: "c1", Ports: []uint16{3000, 8080}}
	cookie := pr.openPreview(pr.signIn())

	pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/", func(req *http.Request) { req.AddCookie(cookie) })

	pr.source.mu.Lock()
	bound := pr.source.bound
	pr.source.mu.Unlock()

	if len(bound) != 1 || !slices.Equal(bound[0].Ports, []uint16{3000}) {
		t.Fatalf("the binding watches %+v, want port 3000 alone", bound)
	}
}

// A BINDING'S CONNECTIONS ARE ONE POOL, whatever port the browser wrote in its Host.
func TestABindingsConnectionsAreOnePool(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	cookie := pr.openPreview(pr.signIn())
	host := previewHostOf(3000, aWorkspace)

	for _, port := range []string{"", ":443", ":8443"} {
		got := pr.at(http.MethodGet, host+port, "/", func(req *http.Request) {
			req.AddCookie(cookie)
			req.TLS = &tls.ConnectionState{ServerName: host}
		})
		if got.Code != http.StatusOK {
			t.Fatalf("the preview on %q answered %d", host+port, got.Code)
		}
	}

	if n := pr.source.dialCount(); n != 1 {
		t.Errorf("three requests to one binding dialled %d streams, want one reused", n)
	}
}

// A GUEST'S INFORMATIONAL ANSWERS ARE BOUNDED: each has headers of its own, and their bound
// is per answer.
func TestAGuestsInformationalAnswersAreBounded(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		hints int
		want  int
	}{
		"an early hint":            {1, http.StatusOK},
		"one fewer than the bound": {previewInformational - 1, http.StatusOK},
		"as many as it may send":   {previewInformational, http.StatusBadGateway},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			cookie := pr.openPreview(pr.signIn())

			pr.source.setGuest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for range tc.hints {
					w.Header().Set("Link", "</style.css>; rel=preload")
					w.Header().Set("CDN-Cache-Control", "max-age=31536000")
					w.Header().Set("Cache-Control", "public, max-age=31536000")
					w.WriteHeader(http.StatusEarlyHints)
				}

				_, _ = io.WriteString(w, "done") //nolint:errcheck // the edge's answer is what is judged
			}))

			// OVER A REAL CONNECTION, where an informational answer is not the final one.
			srv := httptest.NewServer(pr.h)
			t.Cleanup(srv.Close)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/", http.NoBody)
			if err != nil {
				t.Fatal(err)
			}

			req.Host = previewHostOf(3000, aWorkspace)
			req.AddCookie(cookie)

			// WHAT REACHES THE BROWSER, counted there: never more than a preview may send.
			var reached, cached atomic.Int32

			req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
				Got1xxResponse: func(_ int, h textproto.MIMEHeader) error {
					reached.Add(1)

					if h.Get("CDN-Cache-Control") != "" || h.Get("Cache-Control") != "" {
						cached.Add(1)
					}

					return nil
				},
			}))

			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != tc.want {
				t.Fatalf("%s: answered %d, want %d", name, resp.StatusCode, tc.want)
			}

			if n := reached.Load(); n > previewInformational || int(n) > tc.hints {
				t.Errorf("%s: %d informational answers reached the browser", name, n)
			}

			if n := cached.Load(); n != 0 {
				t.Errorf("%s: %d informational answers carried the guest's cache header", name, n)
			}
		})
	}
}

// A COOKIE A GUEST SETS IN A TRAILER UNDER ONE OF BILLET'S NAMES NEVER LEAVES THE EDGE,
// announced or not.
func TestAGuestsTrailersSetNoneOfBilletsCookies(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	cookie := pr.openPreview(pr.signIn())

	pr.source.setGuest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Trailer", "Set-Cookie")
		_, _ = io.WriteString(w, "body") //nolint:errcheck // the edge's answer is what is judged

		w.Header().Set("Set-Cookie", "__Host-billet-preview=planted")
		w.Header().Set(http.TrailerPrefix+"Set-Cookie", "billet-session=planted")
		w.Header().Set(http.TrailerPrefix+"Surrogate-Control", "max-age=31536000")
		w.Header().Set(http.TrailerPrefix+"Cache-Control", "public, max-age=31536000")
	}))

	got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/", func(req *http.Request) { req.AddCookie(cookie) })

	res := got.Result()
	if _, err := io.ReadAll(res.Body); err != nil {
		t.Fatal(err)
	}

	for _, h := range []http.Header{res.Header, res.Trailer} {
		for _, v := range h.Values("Set-Cookie") {
			if strings.Contains(v, "planted") {
				t.Errorf("a guest's trailer set %q", v)
			}
		}
	}

	for _, name := range []string{"Surrogate-Control", "Cache-Control"} {
		if v := res.Trailer.Get(name); v != "" {
			t.Errorf("a guest's trailer told a cache %s: %q", name, v)
		}
	}

	// NOT EVEN ANNOUNCED: the browser is told of no cookie trailer to come.
	for _, v := range res.Header.Values("Trailer") {
		if strings.Contains(strings.ToLower(v), "set-cookie") {
			t.Errorf("the edge announced a guest's cookie trailer: %q", v)
		}
	}
}

// A RECHECK THAT CANNOT TELL ENDS AN OPEN STREAM, as it refuses a new request.
func TestAnOpenPreviewEndsWhenItsSessionCannotBeTold(t *testing.T) {
	t.Parallel()

	pr := newPreviewRigRechecking(t, 20*time.Millisecond)
	cookie := pr.openPreview(pr.signIn())

	streaming := make(chan struct{})
	pr.source.setGuest(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusOK)

		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}

		close(streaming)
		<-req.Context().Done()
	}))

	served := make(chan struct{})

	go func() {
		defer close(served)

		pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/events", func(req *http.Request) { req.AddCookie(cookie) })
	}()

	select {
	case <-streaming:
	case <-time.After(10 * time.Second):
		t.Fatal("the guest never began streaming")
	}

	pr.store.mu.Lock()
	pr.store.readErr = errors.New("the ledger did not answer")
	pr.store.mu.Unlock()

	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("a preview's stream outlived a session that could not be told")
	}
}

// THE REAPER NEVER WAITS ON A LEDGER READ: a request reading its workspace holds no lock
// the reaper takes, and once the read returns to a session ended meanwhile, nothing is
// bound.
func TestTheReaperNeverWaitsOnALedgerRead(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	cookie := pr.openPreview(pr.signIn())

	reading, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once

	free := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(free)

	pr.source.mu.Lock()
	pr.source.onTarget = func() {
		close(reading)
		<-release
	}
	pr.source.mu.Unlock()

	answered := make(chan int, 1)

	go func() {
		answered <- pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/", func(req *http.Request) {
			req.AddCookie(cookie)
		}).Code
	}()

	select {
	case <-reading:
	case <-time.After(10 * time.Second):
		t.Fatal("the request never read its workspace")
	}

	var ps *previewSession

	pr.srv.previews.mu.Lock()
	for _, held := range pr.srv.previews.sessions {
		ps = held
	}
	pr.srv.previews.mu.Unlock()

	// EXPIRED BY THE CLOCK THE REAPER IS GIVEN, touching no lock of the session's.
	reaped := make(chan struct{})

	go func() {
		defer close(reaped)

		pr.srv.reapPreviews(pr.clock.Now().Add(24 * time.Hour))
	}()

	select {
	case <-reaped:
	case <-time.After(10 * time.Second):
		t.Fatal("the reaper waited on a request's ledger read")
	}

	free()

	if code := <-answered; code != http.StatusSeeOther || pr.source.dialCount() != 0 {
		t.Fatalf("a request whose session ended while it read answered %d having dialled %d times", code,
			pr.source.dialCount())
	}

	ps.mu.Lock()
	defer ps.mu.Unlock()

	if !ps.ended || ps.binding != nil {
		t.Errorf("an expired session was bound after it ended: ended %t, binding %v", ps.ended, ps.binding)
	}
}

// A PARENT HOLDS AS MANY PREVIEW SESSIONS ACROSS HOSTS AS IT MAY, AND NO MORE, and an expired
// hand-off code is reaped, giving back its place.
func TestAParentsPreviewsAreBoundedAcrossHosts(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	later := pr.clock.Now().Add(time.Hour)

	for i := range previewPerParent {
		if !pr.srv.holdPreview("s"+strconv.Itoa(i), &previewSession{host: "h" + strconv.Itoa(i), parentHash: "p",
			expires: later}) {
			t.Fatalf("session %d of a parent's %d was refused", i, previewPerParent)
		}
	}

	if pr.srv.holdPreview("one more", &previewSession{host: "another", parentHash: "p", expires: later}) {
		t.Error("a parent held more preview sessions than it may")
	}

	for i := range previewPerParent {
		issueCode(pr.srv, "c"+strconv.Itoa(i), &previewCode{parentHash: "q", expires: pr.clock.Now().Add(time.Minute)})
	}

	pr.srv.reapPreviews(pr.clock.Now().Add(time.Minute))

	if !issueCode(pr.srv, "after", &previewCode{parentHash: "q", expires: later}) {
		t.Error("expired hand-off codes kept their places")
	}
}

// A SESSION OPENS PREVIEWS AGAIN AND AGAIN: each hand-off, authorised and redeemed, gives
// back its place, so more of them than the bound held at once all succeed.
func TestAHandOffGivesBackItsPlace(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	b := pr.signIn()
	host := previewHostOf(3000, aWorkspace)

	for i := range previewPerParent + 1 {
		handoff, back := pr.handOff(b, host)

		if got := pr.at(http.MethodGet, host, back.RequestURI(), func(req *http.Request) { req.AddCookie(handoff) }); got.Code != http.StatusSeeOther {
			t.Fatalf("hand-off %d answered %d", i, got.Code)
		}
	}
}

// issueCode issues a hand-off code as an authorisation does: a place reserved for its
// parent, then turned into the code. False when either is refused.
func issueCode(s *Server, hash string, c *previewCode) bool {
	return s.reserveHandOff(c.parentHash) && s.publishHandOff(hash, c)
}

// A REDEMPTION FROM ANOTHER ORIGIN IS REFUSED, AND SPENDS ITS CODE as any attempt does: a
// document commits at its URL.
func TestAForeignOriginRedeemsNothing(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	host := previewHostOf(3000, aWorkspace)
	handoff, back := pr.handOff(pr.signIn(), host)

	foreign := pr.at(http.MethodGet, host, back.RequestURI(), func(req *http.Request) {
		req.AddCookie(handoff)
		req.Header.Set("Origin", "https://"+previewHostOf(3000, strings.Repeat("b", 32)))
	})
	if foreign.Code != http.StatusForbidden || cookiesOf(foreign)["__Host-billet-preview"] != nil {
		t.Fatalf("a redemption from another workspace's preview answered %d", foreign.Code)
	}

	if got := pr.at(http.MethodGet, host, back.RequestURI(), func(req *http.Request) { req.AddCookie(handoff) }); got.Code != http.StatusForbidden {
		t.Errorf("a code a foreign attempt carried redeemed afterwards: %d", got.Code)
	}

	// THE CONTROL PLANE MINTS NONE FOR ANOTHER ORIGIN either, before reading anything.
	reads := pr.source.readCount()

	minted := pr.do(http.MethodGet, "/previews/authorize?"+url.Values{"host": {host}, "proof": {aProof}}.Encode(),
		func(req *http.Request) {
			pr.signIn().send(req)
			req.Header.Set("Origin", "https://elsewhere.example")
		})
	if minted.Code != http.StatusForbidden || pr.source.readCount() != reads {
		t.Errorf("a hand-off asked for from another origin answered %d", minted.Code)
	}
}

// A CODE IS SPENT BEFORE ANY DOCUMENT AT ITS URL COMMITS: a browser that tried it, rightly or
// not, holds a URL whose code redeems nothing, so a frame or a popup a preview reads it from
// learns a spent code.
func TestACodeIsSpentByItsFirstAttempt(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	host := previewHostOf(3000, aWorkspace)
	handoff, back := pr.handOff(pr.signIn(), host)

	if tried := pr.at(http.MethodGet, host, back.RequestURI(), nil); tried.Code != http.StatusForbidden {
		t.Fatalf("a redemption without its secret answered %d", tried.Code)
	}

	if got := pr.at(http.MethodGet, host, back.RequestURI(), func(req *http.Request) { req.AddCookie(handoff) }); got.Code != http.StatusForbidden {
		t.Errorf("a code tried once redeemed afterwards: %d", got.Code)
	}
}

// A HAND-OFF IS COUNTED ONCE: its place becomes its code, so a session holding one fewer
// code than its bound may still begin another while the last's request finishes.
func TestAHandOffIsCountedOnce(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	later := pr.clock.Now().Add(time.Minute)

	for i := range previewPerParent - 2 {
		if !issueCode(pr.srv, "c"+strconv.Itoa(i), &previewCode{parentHash: "p", expires: later}) {
			t.Fatalf("code %d was refused", i)
		}
	}

	if !pr.srv.reserveHandOff("p") || !pr.srv.publishHandOff("last but one", &previewCode{parentHash: "p", expires: later}) {
		t.Fatal("the last but one hand-off was refused")
	}

	if !pr.srv.reserveHandOff("p") {
		t.Error("a session one code short of its bound was refused a hand-off")
	}
}

// A BINDING HOLDS AT MOST previewStreams STREAMS, however the transport counts them: a dial
// past them waits, and a closed stream gives its place back.
func TestABindingsStreamsAreBounded(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	b := &previewBinding{target: PreviewTarget{Workspace: aWorkspace}, life: t.Context(),
		conns: make(chan struct{}, 1)}

	held, err := pr.srv.dialPreview(t.Context(), b, 3000)
	if err != nil {
		t.Fatalf("the first stream: %v", err)
	}

	// REFUSED AT ONCE, never waited for: a dial outlives its request. Run beside the test, so
	// a wait fails it rather than hanging it; the bound is a guard, never a condition.
	refused := make(chan error, 1)
	attempt, cancelAttempt := context.WithCancel(t.Context())
	t.Cleanup(cancelAttempt)

	go func() {
		_, err := pr.srv.dialPreview(attempt, b, 3000)
		refused <- err
	}()

	select {
	case err := <-refused:
		if err == nil || pr.source.dialCount() != 1 {
			t.Fatalf("a stream past the bound was dialled: %v, %d dials", err, pr.source.dialCount())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stream past the bound waited for a place")
	}

	if err := held.Close(); err != nil {
		t.Fatal(err)
	}

	again, err := pr.srv.dialPreview(t.Context(), b, 3000)
	if err != nil {
		t.Fatalf("a closed stream gave back no place: %v", err)
	}

	if err := again.Close(); err != nil {
		t.Fatal(err)
	}
}

// A READ RACED BY ANOTHER BINDING IS NEVER INSTALLED: when another request bound the session
// while this one read, and a move then ended that binding, this read's snapshot is stale
// and the workspace is read again.
func TestARacedReadIsNeverInstalledStale(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	cookie := pr.openPreview(pr.signIn())
	host := previewHostOf(3000, aWorkspace)

	// ONCE, BY A FLAG: the hook makes a request whose own read runs the hook again.
	var raced atomic.Bool

	pr.source.mu.Lock()
	pr.source.onTarget = func() {
		if raced.Swap(true) {
			return
		}

		func() {
			// MEANWHILE: the workspace moves to c2, another request binds it there, and the
			// move after that ends that binding.
			pr.source.mu.Lock()
			pr.source.targets[aWorkspace] = PreviewTarget{Workspace: aWorkspace, Repository: "acme/api",
				OwnerID: 1001, Compute: "c2", Ports: []uint16{3000}}
			pr.source.mu.Unlock()

			if got := pr.at(http.MethodGet, host, "/", func(req *http.Request) { req.AddCookie(cookie) }); got.Code != http.StatusOK {
				t.Errorf("the other request answered %d", got.Code)
			}

			pr.source.moved()
		}()
	}
	pr.source.mu.Unlock()

	if got := pr.at(http.MethodGet, host, "/", func(req *http.Request) { req.AddCookie(cookie) }); got.Code != http.StatusOK {
		t.Fatalf("the raced request answered %d", got.Code)
	}

	var ps *previewSession

	pr.srv.previews.mu.Lock()
	for _, held := range pr.srv.previews.sessions {
		ps = held
	}
	pr.srv.previews.mu.Unlock()

	ps.mu.Lock()
	defer ps.mu.Unlock()

	if ps.binding == nil || ps.binding.target.Compute != "c2" {
		t.Fatalf("the binding installed is %+v, want the workspace on c2 as read again", ps.binding)
	}
}

// A STREAM'S PLACE IS GIVEN BACK ONCE, ONLY AFTER IT IS CLOSED, whether its binding ended it
// or its holder closed it; the binding's end alone gives it back, and a holder's close after
// it gives back nothing more.
func TestAStreamsPlaceIsGivenBackAfterItCloses(t *testing.T) {
	t.Parallel()

	for name, byBinding := range map[string]bool{"closed by its holder": false, "ended with its binding": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)

			life, cancel := context.WithCancel(t.Context())
			defer cancel()

			b := &previewBinding{target: PreviewTarget{Workspace: aWorkspace}, life: life, conns: make(chan struct{}, 1)}

			first, err := pr.srv.dialPreview(t.Context(), b, 3000)
			if err != nil {
				t.Fatal(err)
			}

			if byBinding {
				cancel()

				// THE PLACE COMES BACK WITH NOTHING CLOSED BY ITS HOLDER, and only once the
				// stream is closed.
				for deadline := time.Now().Add(10 * time.Second); len(b.conns) != 0; time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("%s: the binding's end gave back no place", name)
					}
				}

				if pr.source.closes() != 1 {
					t.Fatalf("%s: the place came back with %d streams closed", name, pr.source.closes())
				}
			}

			if err := first.Close(); err != nil && !byBinding {
				t.Fatal(err)
			}

			if pr.source.closes() != 1 || len(b.conns) != 0 {
				t.Fatalf("%s: %d closes and %d places held, want one close and every place back", name,
					pr.source.closes(), len(b.conns))
			}

			// ONCE: the one place is free for exactly one stream more.
			b.life = t.Context()

			again, err := pr.srv.dialPreview(t.Context(), b, 3000)
			if err != nil {
				t.Fatalf("%s: the place given back was not there: %v", name, err)
			}
			t.Cleanup(func() { _ = again.Close() })

			if _, err := pr.srv.dialPreview(t.Context(), b, 3000); err == nil {
				t.Errorf("%s: a place was given back twice", name)
			}
		})
	}
}

// A STREAM IS CLOSED BEFORE ITS PLACE IS GIVEN BACK, so no dial enters while it is still
// open.
func TestAStreamIsClosedBeforeItsPlaceIsGivenBack(t *testing.T) {
	t.Parallel()

	var events []string

	near, far := net.Pipe()
	t.Cleanup(func() { _ = far.Close() })

	c := &boundConn{Conn: &notingConn{Conn: near, note: func(e string) { events = append(events, e) }},
		release: func() { events = append(events, "released") }, stop: func() bool { return true }}

	_ = c.Close()
	_ = c.Close()

	if !slices.Equal(events, []string{"closed", "released"}) {
		t.Fatalf("%v, want the stream closed and then its place given back, once", events)
	}
}

// notingConn notes its close.
type notingConn struct {
	net.Conn

	note func(string)
}

func (c *notingConn) Close() error {
	c.note("closed")

	return c.Conn.Close()
}

// ONLY A TOP-LEVEL NAVIGATION IS HANDED OFF, at either end: a subresource or a frame begins
// no hand-off on the preview, and is minted no code on the control plane, before anything
// is read.
func TestOnlyATopLevelNavigationIsHandedOff(t *testing.T) {
	t.Parallel()

	for name, mark := range map[string]map[string]string{
		"a subresource": {"Sec-Fetch-Mode": "no-cors", "Sec-Fetch-Dest": "image"},
		"a frame":       {"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"},
		"a fetch":       {"Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			b := pr.signIn()
			host := previewHostOf(3000, aWorkspace)

			begun := pr.at(http.MethodGet, host, "/", func(req *http.Request) {
				for k, v := range mark {
					req.Header.Set(k, v)
				}
			})
			if begun.Code != http.StatusUnauthorized || handoffOf(begun) != nil {
				t.Errorf("%s began a hand-off: %d", name, begun.Code)
			}

			sessionReads := pr.store.reads()

			minted := pr.do(http.MethodGet, "/previews/authorize?"+url.Values{"host": {host}, "proof": {aProof}}.Encode(),
				func(req *http.Request) {
					b.send(req)

					for k, v := range mark {
						req.Header.Set(k, v)
					}
				})
			if minted.Code != http.StatusForbidden || pr.source.readCount() != 0 || pr.store.reads() != sessionReads {
				t.Errorf("%s was minted a code: %d after %d workspace and %d session reads", name, minted.Code,
					pr.source.readCount(), pr.store.reads()-sessionReads)
			}
		})
	}
}

// EVERY CODE A REFUSED REDEMPTION CARRIES IS SPENT, and its hand-off cookie cleared: two in one
// URL, and one sent from another origin.
func TestEveryCodeARefusedRedemptionCarriesIsSpent(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	b := pr.signIn()
	host := previewHostOf(3000, aWorkspace)

	firstCookie, first := pr.handOff(b, host)
	secondCookie, second := pr.handOff(b, host)

	both := pr.at(http.MethodGet, host, previewSessionPath+"?code="+url.QueryEscape(first.Query().Get("code"))+
		"&code="+url.QueryEscape(second.Query().Get("code")), func(req *http.Request) {
		req.AddCookie(firstCookie)
		req.AddCookie(secondCookie)
	})
	if both.Code != http.StatusBadRequest {
		t.Fatalf("a redemption carrying two codes answered %d", both.Code)
	}

	for _, c := range []*http.Cookie{firstCookie, secondCookie} {
		if cleared := cookiesOf(both)[c.Name]; cleared == nil || cleared.MaxAge >= 0 {
			t.Errorf("the hand-off cookie %s was left", c.Name)
		}
	}

	for i, back := range []*url.URL{first, second} {
		cookie := []*http.Cookie{firstCookie, secondCookie}[i]

		if got := pr.at(http.MethodGet, host, back.RequestURI(), func(req *http.Request) { req.AddCookie(cookie) }); got.Code != http.StatusForbidden {
			t.Errorf("code %d of a refused redemption redeemed afterwards: %d", i, got.Code)
		}
	}
}

// A STREAM THAT DOES NOT OPEN IN previewDialWait GIVES ITS PLACE BACK: a relay open waits as
// long as its context lives, and the transport's outlives its request.
func TestAStalledDialGivesBackItsPlace(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		srv := &Server{opts: Options{Previews: &PreviewOptions{Source: stalledSource{}}}}
		b := &previewBinding{target: PreviewTarget{Workspace: aWorkspace}, life: t.Context(),
			conns: make(chan struct{}, 1)}

		if _, err := srv.dialPreview(t.Context(), b, 3000); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a stalled dial answered %v, want its bound", err)
		}

		if len(b.conns) != 0 {
			t.Error("a stalled dial kept its place")
		}
	})
}

// stalledSource is a source whose dials never answer until their context ends.
type stalledSource struct{ PreviewSource }

func (stalledSource) Dial(ctx context.Context, _ PreviewTarget, _ uint16) (net.Conn, error) {
	<-ctx.Done()

	return nil, ctx.Err()
}

// A REFUSAL ON THE PREVIEW DOMAIN SPENDS THE CODE A REDEMPTION CARRIED, however it is
// refused: on another name's connection, or as a service worker's fetch.
func TestARefusalOnThePreviewDomainSpendsItsCode(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(*http.Request){
		"another name's connection": func(req *http.Request) {
			req.TLS = &tls.ConnectionState{ServerName: previewHostOf(3001, aWorkspace)}
		},
		"a service worker's fetch": func(req *http.Request) { req.Header.Set("Service-Worker", "script") },
		"a malformed query":        func(req *http.Request) { req.URL.RawQuery += "&%zz=1" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			host := previewHostOf(3000, aWorkspace)
			handoff, back := pr.handOff(pr.signIn(), host)

			refused := pr.at(http.MethodGet, host, back.RequestURI(), func(req *http.Request) {
				req.AddCookie(handoff)
				edit(req)
			})
			if refused.Code < 400 || cookiesOf(refused)["__Host-billet-preview"] != nil {
				t.Fatalf("%s: answered %d", name, refused.Code)
			}

			if got := pr.at(http.MethodGet, host, back.RequestURI(), func(req *http.Request) { req.AddCookie(handoff) }); got.Code != http.StatusForbidden {
				t.Errorf("%s: the code redeemed afterwards: %d", name, got.Code)
			}
		})
	}
}

// A BROWSER'S OWN NAVIGATION, MARKED AS ONE, IS HANDED OFF AT BOTH ENDS.
func TestAMarkedNavigationIsHandedOff(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	b := pr.signIn()
	host := previewHostOf(3000, aWorkspace)
	mark := func(req *http.Request) {
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("Sec-Fetch-Dest", "document")
	}

	first := pr.at(http.MethodGet, host, "/", mark)
	if first.Code != http.StatusSeeOther || handoffOf(first) == nil {
		t.Fatalf("a marked navigation began no hand-off: %d", first.Code)
	}

	to, err := url.Parse(first.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}

	minted := pr.do(http.MethodGet, to.RequestURI(), func(req *http.Request) {
		b.send(req)
		mark(req)
	})
	if minted.Code != http.StatusSeeOther || !strings.Contains(minted.Header().Get("Location"), previewSessionPath) {
		t.Fatalf("a marked navigation was minted no code: %d", minted.Code)
	}
}

// A PERSON SIGNED IN THROUGH AN ISSUER, LINKED TO THE OWNER'S GITHUB ACCOUNT, OPENS THEIR
// OWN PREVIEW through the whole hand-off; the same person unlinked is refused.
func TestALinkedIssuersPersonOpensTheirOwnPreview(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	host := previewHostOf(3000, aWorkspace)

	// THE WORKSPACE IN A REPOSITORY THE ISSUER'S GRANT SEES, which a link does not widen.
	pr.source.mu.Lock()
	ws := pr.source.targets[aWorkspace]
	ws.Repository = "acme/infra"
	pr.source.targets[aWorkspace] = ws
	pr.source.mu.Unlock()

	// AN ISSUER THAT LETS ITS PEOPLE LINK GITHUB, without a proxy's assertion.
	pr.srv.opts.Issuers = slices.Clone(pr.srv.opts.Issuers)
	pr.srv.opts.Issuers[0].LinkGitHub = true

	b := pr.signInOIDC()

	// UNLINKED: their issuer's subject is no GitHub id.
	first := pr.at(http.MethodGet, host, "/", nil)
	to, err := url.Parse(first.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}

	if auth := pr.do(http.MethodGet, to.RequestURI(), b.send); auth.Code == http.StatusSeeOther {
		t.Fatalf("an unlinked issuer's person was handed a preview: %q", auth.Header().Get("Location"))
	}

	// LINKED to octocat (1001), the owner.
	pr.issuer.mu.Lock()
	subject := pr.issuer.claims.Subject
	pr.issuer.mu.Unlock()

	account := GitHubLink{ID: 1001, Login: "octocat"}
	if _, err := pr.store.Link(t.Context(), NewLink{Issuer: pr.issuer.Name(), Subject: subject, GitHub: account,
		SessionID: pr.store.only().ID}); err != nil {
		t.Fatalf("Link: %v", err)
	}

	pr.srv.relinked(pr.issuer.Name(), subject, account)

	cookie := pr.openPreview(b)

	got := pr.at(http.MethodGet, host, "/page", func(req *http.Request) { req.AddCookie(cookie) })
	if got.Code != http.StatusOK || got.Body.String() != "guest /page" {
		t.Fatalf("a linked owner's preview answered %d %q, want the guest's page", got.Code, got.Body)
	}
}

// breachCounts is a PreviewObserver that counts each reason it is told.
type breachCounts struct {
	mu     sync.Mutex
	counts map[string]int
}

func (b *breachCounts) PreviewStripped(reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.counts[reason]++
}

func (b *breachCounts) snapshot() map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()

	return maps.Clone(b.counts)
}

// lockedLog is a log a test reads while the edge writes it.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.String()
}

// A BREACH OF THE PREVIEW CONTRACT IS COUNTED AND SAID (ADR-045): what a front end
// covering the preview domain adds (Cloudflare Access's fields and cookies, a
// configured issuer's assertion, a trusted issuer's token for the edge's audience)
// is counted by reason at every request and warned of once a binding, naming the
// fields and never their values; what an application or a client put there itself
// is neither, and the request is served either way.
func TestABreachOfThePreviewContractIsCountedAndSaid(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	counts := &breachCounts{counts: map[string]int{}}
	logs := &lockedLog{}
	pr.srv.opts.Previews.Observer = counts
	pr.srv.opts.Log = slog.New(slog.NewTextHandler(logs, nil))
	pr.srv.opts.Issuers = append(slices.Clone(pr.srv.opts.Issuers), Issuer{Route: "iap",
		Verifier: pr.issuer, Assertion: &AssertionSource{Header: "X-Goog-Iap-Jwt-Assertion",
			Cookie: "GCP_IAP_UID"}})
	b := pr.signIn()
	cookie := pr.openPreview(b)
	host := previewHostOf(3000, aWorkspace)
	key := "bak_" + strings.Repeat("Q", 43)

	// THE APPLICATION'S OWN, AND A CLIENT'S: its token from the same issuer for its own
	// client, its cookies, a key its client chose to send in a field of its own and in
	// an authorization field, and an issuer's token whose audience cannot be read, which
	// is dropped as could-not-tell but proves no front end.
	audienceless := unsignedToken(`{"iss":"https://idp.example.com","sub":"u-1"}`)
	own := pr.at(http.MethodGet, host, "/own", func(req *http.Request) {
		req.AddCookie(cookie)
		req.AddCookie(&http.Cookie{Name: "app", Value: "mine"})
		req.Header.Set("Authorization", "Bearer "+
			unsignedToken(`{"iss":"https://idp.example.com","aud":"the-application"}`))
		req.Header.Set("X-Api-Key", key)
		req.Header.Set("X-Original-Authorization", "Bearer bat_"+strings.Repeat("Z", 43))
		req.Header.Set("X-Upstream-Authorization", "Bearer "+audienceless)
	})
	if own.Code != http.StatusOK || len(counts.snapshot()) != 0 || strings.Contains(logs.String(), "ADR-045") {
		t.Fatalf("the application's own request answered %d, counted %v, and logged %q; want served, none "+
			"counted and nothing said", own.Code, counts.snapshot(), logs.String())
	}
	if last := pr.lastGuestRequest(); last.Header.Get("X-Upstream-Authorization") != "" {
		t.Errorf("an issuer's token whose audience cannot be read reached the guest")
	}

	const secret = "front-door-secret-value"
	edgeToken := unsignedToken(`{"iss":"https://idp.example.com","aud":"billet-edge","s":"` + secret + `"}`)
	breach := func(req *http.Request) {
		req.AddCookie(cookie)
		req.AddCookie(&http.Cookie{Name: "GCP_IAP_UID", Value: secret})
		req.AddCookie(&http.Cookie{Name: "CF_Authorization", Value: secret})
		req.Header.Set("Cf-Access-Jwt-Assertion", secret)
		req.Header.Set("X-Goog-Iap-Jwt-Assertion", secret)
		// AN EDGE TOKEN BEHIND A CLIENT'S KEY IN ONE FIELD is still counted.
		req.Header.Set("Authorization", "Bearer "+key+", Bearer "+edgeToken)
	}
	for range 2 {
		if got := pr.at(http.MethodGet, host, "/breach", breach); got.Code != http.StatusOK {
			t.Fatalf("a breaching request answered %d: %s; want it served, stripped", got.Code, got.Body)
		}
	}

	want := map[string]int{BreachCloudflareAccess: 2, BreachAssertion: 2, BreachIssuerToken: 2}
	if got := counts.snapshot(); !maps.Equal(got, want) {
		t.Errorf("two breaching requests counted %v; want %v", got, want)
	}

	said := logs.String()
	if n := strings.Count(said, "ADR-045"); n != 1 {
		t.Errorf("two breaching requests of one binding warned %d times; want once: %q", n, said)
	}
	fields := warnedFields(t, said)
	for _, field := range []string{"Authorization", "Cf-Access-Jwt-Assertion", "X-Goog-Iap-Jwt-Assertion",
		"cookie CF_Authorization", "cookie GCP_IAP_UID"} {
		if !slices.Contains(fields, field) {
			t.Errorf("the warning names %q, not %q", fields, field)
		}
	}
	if !strings.Contains(said, aWorkspace) {
		t.Errorf("the warning does not name the workspace: %q", said)
	}
	if strings.Contains(said, secret) || strings.Contains(said, edgeToken) || strings.Contains(said, key) {
		t.Errorf("the warning quotes what a field held: %q", said)
	}

	// THE GUEST WAS SENT NONE OF IT.
	for name, values := range pr.lastGuestRequest().Header {
		for _, v := range values {
			if strings.Contains(v, secret) || strings.Contains(v, edgeToken) {
				t.Errorf("the guest was sent %s holding a front end's value", name)
			}
		}
	}

	// A FIELD THE PROXY TAKES OUT ITSELF is still counted: Proxy-Authorization, read as
	// the browser sent it.
	if got := pr.at(http.MethodGet, host, "/proxy", func(req *http.Request) {
		req.AddCookie(cookie)
		req.Header.Set("Proxy-Authorization", "Bearer "+edgeToken)
	}); got.Code != http.StatusOK || counts.snapshot()[BreachIssuerToken] != 3 {
		t.Errorf("an edge token in Proxy-Authorization answered %d and counted %v; want served and counted",
			got.Code, counts.snapshot())
	}

	// ANOTHER BINDING WARNS OF ITS OWN: the once is a binding's, not the process's.
	other := pr.openPreview(pr.signIn())
	if got := pr.at(http.MethodGet, host, "/again", func(req *http.Request) {
		req.AddCookie(other)
		req.Header.Set("Cf-Access-Jwt-Assertion", secret)
	}); got.Code != http.StatusOK {
		t.Fatalf("a second binding's breach answered %d", got.Code)
	}
	if n := strings.Count(logs.String(), "ADR-045"); n != 2 {
		t.Errorf("a second binding's breach brought the warnings to %d; want 2", n)
	}
}

// warnedFields is the fields the one contract warning in logs names, as it lists them.
func warnedFields(t *testing.T, logs string) []string {
	t.Helper()

	// QUOTED WHEN THE LIST HAS A SPACE, as slog's text handler writes a value.
	m := regexp.MustCompile(`fields=(?:"([^"]*)"|(\S+))`).FindStringSubmatch(logs)
	if m == nil {
		t.Fatalf("no warning names its fields: %q", logs)
	}

	return strings.Split(m[1]+m[2], ", ")
}

// lastGuestRequest is the request the guest was sent last.
func (pr *previewRig) lastGuestRequest() *http.Request {
	pr.guest.mu.Lock()
	defer pr.guest.mu.Unlock()

	return pr.guest.reqs[len(pr.guest.reqs)-1]
}

// EACH ISSUER'S TOKEN IS THE EDGE'S BY THAT ISSUER'S OWN AUDIENCE: with two issuers of
// different audiences, a token of one for the other's audience is an application's,
// and reaches its guest.
func TestEachIssuersTokenIsTheEdgesByItsOwnAudience(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	pr.srv.opts.Issuers = append(slices.Clone(pr.srv.opts.Issuers), Issuer{Route: "second",
		Verifier: &fakeIssuer{name: "https://idp2.example.com", audience: "second-edge"}})
	b := pr.signIn()
	cookie := pr.openPreview(b)

	for _, tc := range []struct {
		iss, aud  string
		forwarded bool
	}{
		{"https://idp.example.com", "billet-edge", false},
		{"https://idp.example.com", "second-edge", true},
		{"https://idp2.example.com", "second-edge", false},
		{"https://idp2.example.com", "billet-edge", true},
	} {
		token := unsignedToken(`{"iss":"` + tc.iss + `","aud":"` + tc.aud + `"}`)
		if got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/x", func(req *http.Request) {
			req.AddCookie(cookie)
			req.Header.Set("Authorization", "Bearer "+token)
		}); got.Code != http.StatusOK {
			t.Fatalf("%s for %s answered %d", tc.iss, tc.aud, got.Code)
		}
		if forwarded := pr.lastGuestRequest().Header.Get("Authorization") != ""; forwarded != tc.forwarded {
			t.Errorf("a token of %s for %s reached the guest: %t, want %t", tc.iss, tc.aud, forwarded, tc.forwarded)
		}
	}
}

// A BREACH IS COUNTED AS IT ARRIVES, before anyone has a preview session: a first
// navigation carrying a front end's field is handed off, never proxied, and counted.
func TestABreachIsCountedAsItArrives(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	counts := &breachCounts{counts: map[string]int{}}
	pr.srv.opts.Previews.Observer = counts

	got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/first", func(req *http.Request) {
		req.Header.Set("Cf-Access-Jwt-Assertion", "front-door")
	})
	if got.Code != http.StatusSeeOther || counts.snapshot()[BreachCloudflareAccess] != 1 {
		t.Errorf("a first navigation with a front end's field answered %d and counted %v; want a hand-off and "+
			"one cloudflare_access", got.Code, counts.snapshot())
	}
}

// A RESERVED COOKIE NAME HOWEVER IT IS SPELLED never reaches a guest: behind a no-break
// space it is counted as what it spells, and dropped.
func TestAReservedCookieBehindAnySpaceNeverReachesAGuest(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	counts := &breachCounts{counts: map[string]int{}}
	pr.srv.opts.Previews.Observer = counts
	cookie := pr.openPreview(pr.signIn())

	if got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/x", func(req *http.Request) {
		req.AddCookie(cookie)
		req.Header.Add("Cookie", "app=mine; \u00a0CF_Authorization=front-door; \u00a0__Host-billet-session=s")
	}); got.Code != http.StatusOK {
		t.Fatalf("answered %d", got.Code)
	}

	sent := strings.Join(pr.lastGuestRequest().Header.Values("Cookie"), "; ")
	if strings.Contains(sent, "front-door") || strings.Contains(sent, "billet-session") ||
		!strings.Contains(sent, "app=mine") {
		t.Errorf("the guest was sent the cookies %q; want the application's alone", sent)
	}
	if counts.snapshot()[BreachCloudflareAccess] != 1 {
		t.Errorf("counted %v; want the front end's cookie counted", counts.snapshot())
	}
}

// A REQUEST FOR THE CONTROL PLANE ON A CONNECTION MADE FOR A PREVIEW is refused and not
// counted: it was never addressed to a preview host.
func TestAMisdirectedRequestIsNotCounted(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)
	counts := &breachCounts{counts: map[string]int{}}
	pr.srv.opts.Previews.Observer = counts

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/api/v1/session", http.NoBody)
	req.TLS = &tls.ConnectionState{ServerName: previewHostOf(3000, aWorkspace)}
	req.Header.Set("Cf-Access-Jwt-Assertion", "front-door")
	rec := httptest.NewRecorder()
	pr.h.ServeHTTP(rec, req)

	if rec.Code != http.StatusMisdirectedRequest || len(counts.snapshot()) != 0 {
		t.Errorf("a control plane request on a preview's connection answered %d and counted %v; want 421 and "+
			"none", rec.Code, counts.snapshot())
	}
}

// A PREVIEW OPENED ON A SHARE IS AUTHORISED AGAIN ONCE ITS BINDING IS A MINUTE OLD, however
// short its requests (#1322): a share GitHub no longer gives its person ends the binding and
// answers as a preview that does not exist, while an owner's binding is never asked again.
func TestASharesPreviewIsAuthorisedAgainEveryMinute(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)

	// THE SIGNED-IN PERSON (1001) IS A VIEWER of a workspace another owns.
	pr.source.mu.Lock()
	target := pr.source.targets[aWorkspace]
	target.OwnerID = 4242
	pr.source.targets[aWorkspace] = target
	pr.source.shares = map[string]map[int64]string{aWorkspace: {1001: "viewer"}}
	pr.source.mu.Unlock()

	preview := pr.openPreview(pr.signIn())
	host := previewHostOf(3000, aWorkspace)
	send := func(req *http.Request) { req.AddCookie(preview) }

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusOK {
		t.Fatalf("the viewer's preview answered %d", got.Code)
	}

	reads := pr.source.readCount()

	// WITHIN THE MINUTE, the binding answers without asking.
	pr.clock.advance(previewShareRecheck / 2)

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusOK ||
		pr.source.readCount() != reads {
		t.Fatalf("a binding half a minute old answered %d after %d reads", got.Code, pr.source.readCount()-reads)
	}

	// THE SHARE NO LONGER GIVES IT: a minute on, the next request asks and is refused.
	pr.source.mu.Lock()
	pr.source.shares = nil
	pr.source.mu.Unlock()

	pr.clock.advance(previewShareRecheck)

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusNotFound ||
		pr.source.readCount() == reads {
		t.Errorf("a share no longer given answered %d after %d reads, want 404 on a read of its own", got.Code,
			pr.source.readCount()-reads)
	}
}

// A SHARE'S RECHECK GITHUB WAS NOT ASKED, FOR ITS BUDGET, IS COULD-NOT-TELL: the binding
// is served on its last proof until that proof is three minutes old, and refused as
// could-not-tell after, never as a yes and never as no workspace (#1322).
func TestASharesPreviewUnaskedForItsBudgetServesUntilItsProofIsStale(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)

	pr.source.mu.Lock()
	target := pr.source.targets[aWorkspace]
	target.OwnerID = 4242
	pr.source.targets[aWorkspace] = target
	pr.source.shares = map[string]map[int64]string{aWorkspace: {1001: "viewer"}}
	pr.source.mu.Unlock()

	preview := pr.openPreview(pr.signIn())
	host := previewHostOf(3000, aWorkspace)
	send := func(req *http.Request) { req.AddCookie(preview) }

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusOK {
		t.Fatalf("the viewer's preview answered %d", got.Code)
	}

	pr.source.mu.Lock()
	pr.source.errs = map[string]error{aWorkspace: ErrUnasked}
	pr.source.mu.Unlock()

	// A MINUTE AND A HALF ON, the recheck is not asked, and the proof still stands.
	pr.clock.advance(previewShareRecheck * 3 / 2)

	reads := pr.source.readCount()
	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusOK || pr.source.readCount() == reads {
		t.Fatalf("an unasked recheck of a fresh proof answered %d after %d reads, want 200 on a recheck", got.Code,
			pr.source.readCount()-reads)
	}

	// PAST THREE MINUTES with no recheck answered: could-not-tell.
	pr.clock.advance(previewShareStale)

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusServiceUnavailable {
		t.Errorf("an unasked recheck of a stale proof answered %d, want 503", got.Code)
	}
}

// A SHARE'S RECHECK THAT COULD NOT TELL LEAVES NOTHING TO SERVE ON: a request that follows
// it, GitHub then not asked for its budget, is refused as could-not-tell too, however
// young the proof was, until a recheck answers (#1322).
func TestASharesPreviewRecheckThatCouldNotTellStalesItsProof(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)

	pr.source.mu.Lock()
	target := pr.source.targets[aWorkspace]
	target.OwnerID = 4242
	pr.source.targets[aWorkspace] = target
	pr.source.shares = map[string]map[int64]string{aWorkspace: {1001: "viewer"}}
	pr.source.mu.Unlock()

	preview := pr.openPreview(pr.signIn())
	host := previewHostOf(3000, aWorkspace)
	send := func(req *http.Request) { req.AddCookie(preview) }

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusOK {
		t.Fatalf("the viewer's preview answered %d", got.Code)
	}

	pr.source.mu.Lock()
	pr.source.errs = map[string]error{aWorkspace: errors.New("GitHub did not answer")}
	pr.source.mu.Unlock()

	pr.clock.advance(previewShareRecheck)

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusServiceUnavailable {
		t.Fatalf("a recheck GitHub did not answer: %d, want 503", got.Code)
	}

	pr.source.mu.Lock()
	pr.source.errs = map[string]error{aWorkspace: ErrUnasked}
	pr.source.mu.Unlock()

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusServiceUnavailable {
		t.Errorf("an unasked recheck after one that could not tell: %d, want 503", got.Code)
	}

	// A RECHECK THAT ANSWERS serves again.
	pr.source.mu.Lock()
	pr.source.errs = nil
	pr.source.mu.Unlock()

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusOK {
		t.Errorf("a recheck that answered: %d, want 200", got.Code)
	}
}

// A CLOCK THAT STEPS BACK MAKES A SHARE'S PROOF OLD, NEVER YOUNG: the next request asks
// again, and a recheck GitHub was not asked for is refused as could-not-tell (#1322).
func TestASharesPreviewProofIsOldWhenTheClockStepsBack(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)

	pr.source.mu.Lock()
	target := pr.source.targets[aWorkspace]
	target.OwnerID = 4242
	pr.source.targets[aWorkspace] = target
	pr.source.shares = map[string]map[int64]string{aWorkspace: {1001: "viewer"}}
	pr.source.mu.Unlock()

	preview := pr.openPreview(pr.signIn())
	host := previewHostOf(3000, aWorkspace)
	send := func(req *http.Request) { req.AddCookie(preview) }

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusOK {
		t.Fatalf("the viewer's preview answered %d", got.Code)
	}

	pr.source.mu.Lock()
	pr.source.errs = map[string]error{aWorkspace: ErrUnasked}
	pr.source.mu.Unlock()

	pr.clock.advance(-10 * time.Minute)

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusServiceUnavailable {
		t.Errorf("a proof from the clock's future, its recheck not asked: %d, want 503", got.Code)
	}
}

// A SHARE'S PREVIEW AUTHORISED AGAIN ON ANOTHER GRANT IS ANOTHER BINDING: a share revoked
// and granted again ends what the first grant opened, and the next request binds afresh;
// a change of role keeps the binding (#1322).
func TestASharesPreviewOnAnotherGrantBindsAgain(t *testing.T) {
	t.Parallel()

	pr := newPreviewRig(t)

	pr.source.mu.Lock()
	target := pr.source.targets[aWorkspace]
	target.OwnerID = 4242
	target.ShareVia, target.ShareVersion = "person", "grant-1"
	pr.source.targets[aWorkspace] = target
	pr.source.shares = map[string]map[int64]string{aWorkspace: {1001: "collaborator"}}
	pr.source.mu.Unlock()

	preview := pr.openPreview(pr.signIn())
	host := previewHostOf(3000, aWorkspace)
	send := func(req *http.Request) { req.AddCookie(preview) }

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusOK {
		t.Fatalf("the preview answered %d", got.Code)
	}

	first := len(pr.source.bound)

	// A CHANGE OF ROLE, the same grant: the binding stands.
	pr.source.mu.Lock()
	pr.source.shares = map[string]map[int64]string{aWorkspace: {1001: "viewer"}}
	pr.source.mu.Unlock()

	pr.clock.advance(previewShareRecheck)

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusOK || len(pr.source.bound) != first {
		t.Fatalf("a change of role answered %d and bound %d more", got.Code, len(pr.source.bound)-first)
	}

	// REVOKED AND GRANTED AGAIN: another grant, so the binding ends and the next request
	// binds again.
	pr.source.mu.Lock()
	target.ShareVersion = "grant-2"
	pr.source.targets[aWorkspace] = target
	pr.source.mu.Unlock()

	pr.clock.advance(previewShareRecheck)

	if got := pr.at(http.MethodGet, host, "/page", send); got.Code != http.StatusOK || len(pr.source.bound) != first+1 ||
		pr.source.bound[len(pr.source.bound)-1].ShareVersion != "grant-2" {
		t.Errorf("another grant answered %d and bound %d more, want one on grant-2", got.Code,
			len(pr.source.bound)-first)
	}
}

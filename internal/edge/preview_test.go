package edge

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/webauth"
)

const (
	previewDomain = "previews.example-preview.net"
	aWorkspace    = "0123456789abcdef0123456789abcdef"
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
}

func (f *fakeSource) Target(_ context.Context, ws string) (PreviewTarget, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.reads++

	if err := f.errs[ws]; err != nil {
		return f.targets[ws], err
	}

	t, ok := f.targets[ws]
	if !ok {
		return PreviewTarget{}, ErrNoWorkspace
	}

	return t, nil
}

func (f *fakeSource) Bind(ctx context.Context, _ PreviewTarget) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)

	f.mu.Lock()
	f.binds = append(f.binds, cancel)
	f.mu.Unlock()

	return ctx, cancel
}

func (f *fakeSource) Dial(context.Context, PreviewTarget, uint16) (net.Conn, error) {
	near, far := net.Pipe()

	f.mu.Lock()
	f.dials++
	guest := f.guest
	f.mu.Unlock()

	srv := &http.Server{Handler: guest, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(&oneConn{conn: far}) }() //nolint:errcheck // the guest ends when its one connection does

	return near, nil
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
		Recheck: 5 * time.Minute, Served: webauth.NewScope([]string{"acme"}, nil), Store: r.store, GitHub: r.gh,
		Issuers: []Issuer{{Route: "corp", Verifier: r.issuer, Grant: webauth.NewScope(nil, []string{"acme/infra"})}},
		API:     r.api, Schema: []byte(`{}`), Now: r.clock.Now, Log: slog.New(slog.DiscardHandler),
		Previews: &PreviewOptions{Parse: parsePreview, Source: pr.source,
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

	auth := pr.do(http.MethodGet, to.RequestURI(), b.send)
	if auth.Code != http.StatusSeeOther {
		pr.t.Fatalf("authorize answered %d: %s", auth.Code, auth.Body)
	}

	back, err := url.Parse(auth.Header().Get("Location"))
	if err != nil || back.Host != host || back.Path != previewSessionPath {
		pr.t.Fatalf("authorize sent the browser to %q, want the preview's hand-off", back)
	}

	redeem := pr.at(http.MethodGet, host, back.RequestURI(), nil)
	if redeem.Code != http.StatusSeeOther || redeem.Header().Get("Location") != "/page?x=1" {
		pr.t.Fatalf("the hand-off answered %d to %q", redeem.Code, redeem.Header().Get("Location"))
	}

	c := cookiesOf(redeem)["__Host-billet-preview"]
	if c == nil || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" {
		pr.t.Fatalf("the preview cookie is %+v", c)
	}

	return c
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

			auth := pr.do(http.MethodGet, "/previews/authorize?"+url.Values{"host": {host}, "return": {"/"}}.Encode(),
				b.send)
			if auth.Code != http.StatusSeeOther {
				t.Fatalf("authorize answered %d: %s", auth.Code, auth.Body)
			}

			back, _ := url.Parse(auth.Header().Get("Location")) //nolint:errcheck // a bad location fails below
			pr.clock.advance(tc.advance)

			if tc.twice {
				if first := pr.at(http.MethodGet, host, back.RequestURI(), nil); first.Code != http.StatusSeeOther {
					t.Fatalf("the first redemption answered %d", first.Code)
				}
			}

			again := pr.at(http.MethodGet, tc.host(host), back.RequestURI(), nil)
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
			got := pr.do(http.MethodGet, "/previews/authorize?"+url.Values{"host": {host}}.Encode(), pr.signIn().send)

			if got.Code != tc.want {
				t.Fatalf("%s: authorize answered %d %q, want %d", name, got.Code, got.Body, tc.want)
			}

			if strings.Contains(got.Body.String(), "ledger") {
				t.Errorf("%s: the refusal quoted what the source said: %q", name, got.Body)
			}
		})
	}
}

// ONLY A GITHUB PERSON IS AN OWNER, BY THEIR NUMERIC ID: an issuer's subject, a person
// with no id, or the right login with another id previews nothing.
func TestOnlyAGitHubPersonsIDOwnsAPreview(t *testing.T) {
	t.Parallel()

	target := PreviewTarget{Repository: "acme/api", OwnerID: 1001, Ports: []uint16{3000}}
	scope := webauth.NewScope([]string{"acme"}, nil)
	far := time.Now().Add(time.Hour)

	for name, tc := range map[string]struct {
		p    webauth.Principal
		want bool
	}{
		"the owner":          {webauth.Principal{Kind: webauth.KindGitHub, Subject: "octocat", SubjectID: "1001"}, true},
		"another id":         {webauth.Principal{Kind: webauth.KindGitHub, Subject: "octocat", SubjectID: "1002"}, false},
		"no id":              {webauth.Principal{Kind: webauth.KindGitHub, Subject: "octocat"}, false},
		"an issuer, same id": {webauth.Principal{Kind: webauth.KindOIDC, Subject: "1001", SubjectID: "1001"}, false},
	} {
		g := webauth.NewGrant(t.Context(), tc.p, scope, far)

		if got := mayPreview(g, target, 3000); got != tc.want {
			t.Errorf("%s: may preview %t, want %t", name, got, tc.want)
		}
	}
}

// BILLET'S CREDENTIALS, AND A FRONT END'S, NEVER REACH A GUEST; THE APPLICATION'S DO. One
// request carries every one of them, and the guest is shown what it is sent.
func TestBilletsCredentialsNeverReachAGuest(t *testing.T) {
	t.Parallel()

	issuerToken := unsignedToken(`{"iss":"https://idp.example.com","sub":"u-1"}`)

	for name, tc := range map[string]struct {
		authorization string
		forwarded     bool
	}{
		"the application's bearer token": {"Bearer app-token-123", true},
		"the application's basic auth":   {"Basic dXNlcjpwYXNz", true},
		"a billet API token":             {"Bearer bat_abcdef", false},
		"a trusted issuer's token":       {"Bearer " + issuerToken, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pr := newPreviewRig(t)
			b := pr.signIn()
			cookie := pr.openPreview(b)

			got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/x", func(req *http.Request) {
				req.AddCookie(cookie)
				req.AddCookie(&http.Cookie{Name: "__Host-billet-session", Value: b.session})
				req.AddCookie(&http.Cookie{Name: "__Host-billet-csrf", Value: b.csrf})
				req.AddCookie(&http.Cookie{Name: "billet-signin", Value: "x"})
				req.AddCookie(&http.Cookie{Name: "CF_Authorization", Value: "cf"})
				req.AddCookie(&http.Cookie{Name: "app", Value: "mine"})
				req.Header.Set("Cf-Access-Jwt-Assertion", "jwt")
				req.Header.Set("Cf-Access-Client-Id", "id")
				req.Header.Set("Cf-Access-Client-Secret", "secret")
				req.Header.Set("Authorization", tc.authorization)
				req.Header.Set("X-Forwarded-For", "6.6.6.6")
			})
			if got.Code != http.StatusOK {
				t.Fatalf("the preview answered %d %q", got.Code, got.Body)
			}

			sent := pr.guest.last()

			if c := sent.Header.Get("Cookie"); c != "app=mine" {
				t.Errorf("the guest was sent the cookies %q, want the application's alone", c)
			}

			for _, h := range []string{"Cf-Access-Jwt-Assertion", "Cf-Access-Client-Id", "Cf-Access-Client-Secret"} {
				if sent.Header.Get(h) != "" {
					t.Errorf("the guest was sent %s", h)
				}
			}

			if got := sent.Header.Get("Authorization"); (got == tc.authorization) != tc.forwarded {
				t.Errorf("the guest was sent Authorization %q; forwarded should be %t", got, tc.forwarded)
			}

			if xff := sent.Header.Get("X-Forwarded-For"); strings.Contains(xff, "6.6.6.6") {
				t.Errorf("the guest was sent the browser's own X-Forwarded-For %q, not one written fresh", xff)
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
			pr.source.guest = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.WriteHeader(http.StatusOK)

				if err := http.NewResponseController(w).Flush(); err != nil {
					return
				}

				close(streaming)
				<-req.Context().Done()
			})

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
			before := pr.source.reads
			pr.source.guest = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "after the move") //nolint:errcheck // the test reads what came back
			})

			got := pr.at(http.MethodGet, previewHostOf(3000, aWorkspace), "/",
				func(req *http.Request) { req.AddCookie(cookie) })
			if got.Code != http.StatusOK || got.Body.String() != "after the move" || pr.source.reads == before {
				t.Fatalf("after a move the preview answered %d %q having read the workspace %d more times",
					got.Code, got.Body, pr.source.reads-before)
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

	authorize := "/previews/authorize?" + url.Values{"host": {host}}.Encode()

	bearer := pr.do(http.MethodGet, authorize, func(req *http.Request) { req.Header.Set("Authorization", "Bearer x") })
	if bearer.Code != http.StatusUnauthorized {
		t.Errorf("authorize with a bearer token answered %d, want 401", bearer.Code)
	}

	anon := pr.do(http.MethodGet, authorize, nil)
	if loc := anon.Header().Get("Location"); anon.Code != http.StatusSeeOther ||
		!strings.HasPrefix(loc, "/auth/github/start?") || mustQuery(t, loc).Get("return") != authorize {
		t.Errorf("authorize with no session answered %d to %q, want sign-in returning to it", anon.Code, loc)
	}

	if got := pr.do(http.MethodGet, "/previews/authorize?host=billet.example.com", nil); got.Code != http.StatusBadRequest {
		t.Errorf("authorize for a host that is no preview's answered %d, want 400", got.Code)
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

	if pr.source.reads != 0 {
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

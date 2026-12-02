package edge

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/oidc"
	"github.com/junioryono/billet/internal/webauth"
)

// The header and cookie the proxy in these tests puts its token in: Cloudflare
// Access's, as measured 2026-12-01.
const (
	proxyHeader = "Cf-Access-Jwt-Assertion"
	proxyCookie = "CF_Authorization"
)

// tokenIssuer is an identity-aware proxy's issuer: it vouches for exactly the
// tokens it was given, refuses every other, and can be made could-not-tell.
type tokenIssuer struct {
	mu       sync.Mutex
	name     string
	audience string
	tokens   map[string]oidc.Claims
	err      error
	verified int
	// during, when set, runs once inside the next Verify, outside the lock: what
	// lands while the issuer is being asked.
	during func()
}

func (f *tokenIssuer) Name() string     { return f.name }
func (f *tokenIssuer) CanSignIn() bool  { return false }
func (f *tokenIssuer) Audience() string { return f.audience }

func (f *tokenIssuer) Verify(_ context.Context, raw string, _ time.Time) (oidc.Claims, error) {
	f.mu.Lock()
	during := f.during
	f.during = nil
	f.mu.Unlock()
	if during != nil {
		during()
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.verified++
	if f.err != nil {
		return oidc.Claims{}, f.err
	}
	c, ok := f.tokens[raw]
	if !ok {
		return oidc.Claims{}, oidc.ErrRefused
	}

	return c, nil
}

func (f *tokenIssuer) AuthorizeURL(context.Context, string, string, string, string, time.Time) (string, error) {
	return "", errors.New("a proxy's issuer has no sign-in page")
}

func (f *tokenIssuer) Exchange(context.Context, string, string, string, string, time.Time) (oidc.Claims, error) {
	return oidc.Claims{}, errors.New("a proxy's issuer has no sign-in page")
}

func (f *tokenIssuer) set(edit func(*tokenIssuer)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	edit(f)
}

func (f *tokenIssuer) asked() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.verified
}

// proxyTokens are what a proxy's issuer in these tests vouches for: Ursula
// (tok-ursula, 24 hours), Victor (tok-victor) and Ursula again on a token that
// lasts an hour (tok-short).
func proxyTokens(now time.Time) map[string]oidc.Claims {
	return map[string]oidc.Claims{
		"tok-ursula": {Subject: "u-1", Name: "ursula@example.com", Email: "ursula@example.com",
			Expiry: now.Add(24 * time.Hour)},
		"tok-victor": {Subject: "u-2", Name: "victor@example.com", Email: "victor@example.com",
			Expiry: now.Add(24 * time.Hour)},
		"tok-short": {Subject: "u-1", Name: "ursula@example.com", Expiry: now.Add(time.Hour)},
	}
}

// newProxyRig is a rig whose edge also trusts three proxies' issuers: "access",
// whose people link GitHub; "elsewhere", whose grant covers nothing served; and
// "plain", whose people do not link, so its cookie is read.
func newProxyRig(t *testing.T) *rig {
	t.Helper()

	r := newRig(t, nil)
	now := r.clock.Now()
	r.proxy = &tokenIssuer{name: "https://acme.cloudflareaccess.com", tokens: proxyTokens(now)}
	r.plain = &tokenIssuer{name: "https://plain.cloudflareaccess.com", tokens: proxyTokens(now)}
	r.elsewhere = &tokenIssuer{name: "https://elsewhere.example", tokens: map[string]oidc.Claims{
		"tok-anything": {Subject: "e-1", Expiry: now.Add(time.Hour)},
	}}
	r.restart(t.Context(), r.clock.Now)

	return r
}

// through is a request coming through the proxy with token in its header.
func through(token string) func(*http.Request) {
	return func(req *http.Request) { req.Header.Set(proxyHeader, token) }
}

// both is a request carrying a browser's session and coming through the proxy.
func both(b signedIn, token string) func(*http.Request) {
	return func(req *http.Request) {
		b.send(req)
		req.Header.Set(proxyHeader, token)
	}
}

// proxySignIn is a browser signed in through the proxy of route with token.
func (r *rig) proxySignInAt(route, token string) signedIn {
	r.t.Helper()

	rec := r.do(http.MethodGet, "/auth/oidc/"+route+"/start?return=/jobs", through(token))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != origin+"/jobs" {
		r.t.Fatalf("a sign-in through the proxy: %d %s %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	c := cookiesOf(rec)
	s, csrf := c["__Host-billet-session"], c["__Host-billet-csrf"]
	if s == nil || !s.HttpOnly || !s.Secure || csrf == nil {
		r.t.Fatalf("session cookies %+v and %+v", s, csrf)
	}

	return signedIn{session: s.Value, csrf: csrf.Value}
}

// proxySignIn is a browser signed in through the "access" proxy with token.
func (r *rig) proxySignIn(token string) signedIn {
	r.t.Helper()

	return r.proxySignInAt("access", token)
}

// whoIs is what /api/v1/who answered a request.
func whoIs(t *testing.T, rec *http.Response) map[string]any {
	t.Helper()

	var out map[string]any
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatalf("decode the answer: %v", err)
	}

	return out
}

// cleared says a response removed both of the browser's session cookies.
func cleared(rec *httptest.ResponseRecorder) bool {
	c := cookiesOf(rec)
	s, csrf := c["__Host-billet-session"], c["__Host-billet-csrf"]

	return s != nil && s.MaxAge < 0 && s.Value == "" && csrf != nil && csrf.MaxAge < 0 && csrf.Value == ""
}

// A PROXY'S TOKEN SIGNS A PERSON IN AT ITS ISSUER'S START, AT ONCE: no redirect
// to the issuer, an ordinary session with its cookie and CSRF token, the issuer's
// grant, an end no later than the token's, and a row saying the proxy made it.
func TestAProxysTokenSignsAPersonIn(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")

	row := r.store.only()
	if row.Kind != "oidc" || row.Issuer != "https://acme.cloudflareaccess.com" || row.Subject != "u-1" ||
		row.DisplayName != "ursula@example.com" || !row.ExpiresAt.Equal(r.clock.Now().Add(12*time.Hour)) ||
		!row.ByAssertion {
		t.Fatalf("the session = %+v; want Ursula's, by the issuer, for the session lifetime, by assertion", row)
	}

	rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula"))
	if rec.Code != http.StatusOK {
		t.Fatalf("a request of the session: %d %s", rec.Code, rec.Body)
	}
	who := whoIs(t, rec.Result())
	if who["subject"] != "u-1" || fmt.Sprint(who["repositories"]) != "[acme/infra]" || who["github"] != "" {
		t.Errorf("the request is for %v; want Ursula, seeing the issuer's grant, no GitHub person", who)
	}

	// NO LONGER THAN THE TOKEN: one that ends sooner than the lifetime ends the
	// session with it.
	short := newProxyRig(t)
	short.proxySignIn("tok-short")
	if got := short.store.only().ExpiresAt; !got.Equal(short.clock.Now().Add(time.Hour)) {
		t.Errorf("a session from a token lasting an hour expires at %s; want with the token", got)
	}
}

// A SIGN-IN THE PROXY'S TOKEN DOES NOT PROVE WRITES NOTHING: none, two, one the
// issuer refuses, one it cannot be asked about, one already expired, one whose
// issuer's grant covers nothing served, and a cookie alone for an issuer whose
// people link GitHub; and the issuer has no callback.
func TestAProxySignInThatProvesNothingWritesNothing(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		route  string
		edit   func(*http.Request)
		issuer func(*tokenIssuer)
		status int
		code   string
	}{
		"no token": {"/auth/oidc/access/start", nil, nil, http.StatusUnauthorized, "unauthenticated"},
		"two headers": {"/auth/oidc/access/start", func(req *http.Request) {
			req.Header.Add(proxyHeader, "tok-ursula")
			req.Header.Add(proxyHeader, "tok-victor")
		}, nil, http.StatusBadRequest, "bad_request"},
		"two cookies and no header": {"/auth/oidc/plain/start", func(req *http.Request) {
			req.Header.Set("Cookie", proxyCookie+"=tok-ursula; "+proxyCookie+"=tok-victor")
		}, nil, http.StatusBadRequest, "bad_request"},
		"a cookie alone for an issuer whose people link": {"/auth/oidc/access/start", func(req *http.Request) {
			req.Header.Set("Cookie", proxyCookie+"=tok-ursula")
		}, nil, http.StatusUnauthorized, "unauthenticated"},
		"a token the issuer refuses": {"/auth/oidc/access/start", through("tok-forged"), nil,
			http.StatusForbidden, "forbidden"},
		"an issuer that cannot be asked": {"/auth/oidc/access/start", through("tok-ursula"),
			func(f *tokenIssuer) { f.err = fmt.Errorf("%w: down", oidc.ErrUnavailable) },
			http.StatusServiceUnavailable, "unavailable"},
		"an expired token": {"/auth/oidc/access/start", through("tok-ursula"), func(f *tokenIssuer) {
			c := f.tokens["tok-ursula"]
			c.Expiry = time.Unix(1, 0)
			f.tokens["tok-ursula"] = c
		}, http.StatusForbidden, "forbidden"},
		"a grant covering nothing served": {"/auth/oidc/elsewhere/start", through("tok-anything"), nil,
			http.StatusForbidden, "forbidden"},
		"the callback": {"/auth/oidc/access/callback?code=x&state=y", through("tok-ursula"), nil,
			http.StatusNotFound, "not_found"},
	} {
		r := newProxyRig(t)
		if tc.issuer != nil {
			r.proxy.set(tc.issuer)
		}

		rec := r.do(http.MethodGet, tc.route, tc.edit)
		if rec.Code != tc.status || codeOf(rec) != tc.code {
			t.Errorf("%s: %d %s; want %d %s", name, rec.Code, rec.Body, tc.status, tc.code)
		}
		if r.store.created != 0 || cookiesOf(rec)["__Host-billet-session"] != nil {
			t.Errorf("%s: a session was written or set", name)
		}
	}

	// THE COOKIE ALONE SIGNS IN WHEN NO HEADER CAME, for an issuer whose people do
	// not link GitHub.
	r := newProxyRig(t)
	rec := r.do(http.MethodGet, "/auth/oidc/plain/start", func(req *http.Request) {
		req.Header.Set("Cookie", proxyCookie+"=tok-ursula")
	})
	if rec.Code != http.StatusSeeOther || r.store.created != 1 {
		t.Errorf("a sign-in from the cookie alone: %d %s", rec.Code, rec.Body)
	}
}

// A SESSION THE PROXY'S TOKEN MADE IS HELD TO IT ON EVERY REQUEST: without the
// proxy's token, with one the issuer refuses, or one past its expiry, the request
// is refused and the browser's cookies kept; with another person's, refused and
// both cookies cleared; with an issuer that cannot be asked, could-not-tell. None
// of these ends the session, nor what its grant is running.
func TestASessionMadeFromAProxysTokenIsHeldToIt(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens["tok-stale"] = oidc.Claims{Subject: "u-1", Expiry: r.clock.Now().Add(-30 * time.Second)}
	})

	// A REQUEST THE GRANT AUTHORISED, held open across every refusal below: a
	// refusal that ended the grant would end it.
	waiting := make(chan *httptest.ResponseRecorder, 1)
	go func() { waiting <- r.do(http.MethodGet, "/api/v1/wait", both(b, "tok-ursula")) }()
	select {
	case <-r.api.entered:
	case rec := <-waiting:
		t.Fatalf("the held-open request was refused: %d %s", rec.Code, rec.Body)
	case <-time.After(10 * time.Second):
		t.Fatal("the held-open request never reached the API")
	}
	r.srv.mu.Lock()
	held := r.srv.live[r.sessionIDOf(b)].grant
	r.srv.mu.Unlock()

	for name, tc := range map[string]struct {
		edit    func(*http.Request)
		issuer  func(*tokenIssuer)
		status  int
		message string
		clears  bool
	}{
		"no token": {b.send, nil, http.StatusUnauthorized, "did not come through it", false},
		"the cookie, which an issuer whose people link never reads": {func(req *http.Request) {
			req.Header.Set("Cookie", "__Host-billet-session="+b.session+"; "+proxyCookie+"=tok-ursula")
		}, nil, http.StatusUnauthorized, "did not come through it", false},
		"two tokens": {func(req *http.Request) {
			b.send(req)
			req.Header.Add(proxyHeader, "tok-ursula")
			req.Header.Add(proxyHeader, "tok-ursula")
		}, nil, http.StatusUnauthorized, "did not come through it", false},
		"a token the issuer refuses": {both(b, "tok-forged"), nil, http.StatusUnauthorized,
			"not one its issuer vouches for", false},
		"a token past its expiry": {both(b, "tok-stale"), nil, http.StatusUnauthorized,
			"not one its issuer vouches for", false},
		"another person's token": {both(b, "tok-victor"), nil, http.StatusUnauthorized,
			"somebody other than the session's person", true},
		"an issuer that cannot be asked": {both(b, "tok-ursula"),
			func(f *tokenIssuer) { f.err = fmt.Errorf("%w: down", oidc.ErrUnavailable) },
			http.StatusServiceUnavailable, "could not be checked", false},
	} {
		if tc.issuer != nil {
			r.proxy.set(tc.issuer)
		}

		rec := r.do(http.MethodGet, "/api/v1/who", tc.edit)
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.message) || cleared(rec) != tc.clears ||
			(!tc.clears && len(cookiesOf(rec)) != 0) {
			t.Errorf("%s: %d %s, cookies %v; want %d saying %q, cleared %v", name, rec.Code, rec.Body,
				cookiesOf(rec), tc.status, tc.message, tc.clears)
		}

		if !held.Holds() {
			t.Fatalf("%s ended the grant the held-open request runs on", name)
		}

		r.proxy.set(func(f *tokenIssuer) { f.err = nil })
		if rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")); rec.Code != http.StatusOK {
			t.Fatalf("after %s, the session's own request: %d %s; want it standing", name, rec.Code, rec.Body)
		}
	}

	select {
	case rec := <-waiting:
		t.Fatalf("a refusal ended what the session's grant was running: %d %s", rec.Code, rec.Body)
	default:
	}
	if !r.store.only().EndedAt.IsZero() {
		t.Error("a refused request ended the session")
	}

	// SIGNING OUT IS REFUSED ONLY FOR ANOTHER PERSON'S TOKEN: the cookie is then not
	// this requester's to end. Without the proxy's token it ends the session, since
	// ending grants nothing, and with it whatever the session's grant was running.
	out := r.do(http.MethodPost, "/auth/sign-out", func(req *http.Request) {
		both(b, "tok-victor")(req)
		req.Header.Set("Origin", origin)
		req.Header.Set(webauth.CSRFHeader, b.csrf)
	})
	if out.Code != http.StatusUnauthorized || !cleared(out) || !r.store.only().EndedAt.IsZero() {
		t.Errorf("signing out with another person's token: %d %s; want it refused and the session standing",
			out.Code, out.Body)
	}
	out = r.do(http.MethodPost, "/auth/sign-out", func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", origin)
		req.Header.Set(webauth.CSRFHeader, b.csrf)
	})
	if out.Code != http.StatusNoContent || r.store.only().EndedAt.IsZero() {
		t.Errorf("signing out without the proxy's token: %d %s; want the session ended", out.Code, out.Body)
	}
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("signing out did not end what the session's grant was running")
	}
}

// A SESSION A PROXY'S TOKEN MADE IS NEVER RELEASED FROM THE PROXY by a
// configuration that stopped naming the issuer's assertion: it is asked to sign
// in again, its cookies cleared, never served on its cookie alone.
func TestASessionStaysHeldWhenItsIssuerDropsTheAssertion(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignInAt("plain", "tok-ursula")

	if r.srv.opts.Issuers[3].Route != "plain" {
		t.Fatal("the rig's issuers moved, so this test names the wrong one")
	}
	r.srv.opts.Issuers[3].Assertion = nil

	rec := r.do(http.MethodGet, "/api/v1/who", b.send)
	if rec.Code != http.StatusUnauthorized || codeOf(rec) != "sign_in_again" || !cleared(rec) {
		t.Errorf("a proxy's session after its issuer dropped the assertion: %d %s; want sign in again, cleared",
			rec.Code, rec.Body)
	}
}

// A SESSION OF ANOTHER KIND IS NOT HELD TO A PROXY'S TOKEN, and asks the proxy's
// issuer nothing: a GitHub person's session is served without one.
func TestAGitHubSessionAsksTheProxyNothing(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.signIn()

	if rec := r.do(http.MethodGet, "/api/v1/who", b.send); rec.Code != http.StatusOK {
		t.Fatalf("a GitHub person's request with no proxy token: %d %s", rec.Code, rec.Body)
	}
	if n := r.proxy.asked(); n != 0 {
		t.Errorf("the proxy's issuer was asked %d times about a GitHub person's session", n)
	}
}

// jwtFor is a token-shaped string naming iss, which IssuerOf reads and nothing
// verifies: the stand-ins answer for it by its whole text.
func jwtFor(t *testing.T, iss, sub string) string {
	t.Helper()

	claims, err := json.Marshal(map[string]any{"iss": iss, "sub": sub})
	if err != nil {
		t.Fatal(err)
	}

	return "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
}

// A PROXY'S TOKEN IS NEVER A CREDENTIAL ON ITS OWN: alone it authenticates no
// API request; presented as a bearer token it is refused before its issuer is
// asked, since it is a browser's token; beside an issuer's bearer token it is not
// a second credential, and the bearer's person is served; and beside a session
// cookie it does not stand in for the CSRF token a mutation needs.
func TestAProxysTokenIsNeverACredentialAlone(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)

	alone := r.do(http.MethodGet, "/api/v1/who", through("tok-ursula"))
	if alone.Code != http.StatusUnauthorized || !strings.Contains(alone.Body.String(), "sign in, or present") {
		t.Errorf("an API request with the proxy's token alone: %d %s; want no credential", alone.Code, alone.Body)
	}

	proxyJWT := jwtFor(t, "https://acme.cloudflareaccess.com", "u-1")
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens[proxyJWT] = oidc.Claims{Subject: "u-1", Expiry: r.clock.Now().Add(time.Hour)}
	})
	asBearer := r.do(http.MethodGet, "/api/v1/who", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+proxyJWT)
	})
	if asBearer.Code != http.StatusUnauthorized || r.proxy.asked() != 0 {
		t.Errorf("the proxy's token as a bearer token: %d %s, its issuer asked %d times; want it refused unasked",
			asBearer.Code, asBearer.Body, r.proxy.asked())
	}

	r.issuer.mu.Lock()
	r.issuer.claims = oidc.Claims{Subject: "u-9", Name: "a program", Expiry: r.clock.Now().Add(time.Hour)}
	r.issuer.mu.Unlock()

	beside := r.do(http.MethodGet, "/api/v1/who", func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+jwtFor(t, "https://idp.example.com", "u-9"))
		req.Header.Set(proxyHeader, "tok-ursula")
	})
	if beside.Code != http.StatusOK || whoIs(t, beside.Result())["subject"] != "u-9" || r.proxy.asked() != 0 {
		t.Errorf("an issuer's bearer token beside the proxy's: %d %s, the proxy asked %d times; want the "+
			"bearer's person, the proxy unasked", beside.Code, beside.Body, r.proxy.asked())
	}

	b := r.proxySignIn("tok-ursula")
	post := r.do(http.MethodPost, "/api/v1/who", func(req *http.Request) {
		both(b, "tok-ursula")(req)
		req.Header.Set("Origin", origin)
	})
	if post.Code != http.StatusForbidden || !strings.Contains(post.Body.String(), "X-Billet-CSRF") {
		t.Errorf("a mutation with the session and the proxy's token but no CSRF token: %d %s", post.Code, post.Body)
	}
}

package edge

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/oidc"
	"github.com/junioryono/billet/internal/webauth"
)

// accessIssuer is the proxy's issuer newProxyRig trusts.
const accessIssuer = "https://acme.cloudflareaccess.com"

// doForm is a request with a form body.
func (r *rig) doForm(target string, form url.Values, edit func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(r.t.Context(), http.MethodPost, origin+target,
		strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if edit != nil {
		edit(req)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)

	return rec
}

var formTokenIn = regexp.MustCompile(`name="form_token" value="([^"]+)"`)

// linkForm is the form token the link page gives a browser's session, the
// request coming through the proxy as Ursula.
func (r *rig) linkForm(b signedIn) string {
	r.t.Helper()

	const token = "tok-ursula"

	page := r.do(http.MethodGet, "/auth/link/github?return=/jobs", both(b, token))
	m := formTokenIn.FindStringSubmatch(page.Body.String())
	if page.Code != http.StatusOK || m == nil {
		r.t.Fatalf("the link page: %d %s", page.Code, page.Body)
	}

	return m[1]
}

// removeFormIn is the link page's removal form: its token and the account it
// shows linked.
var removeFormIn = regexp.MustCompile(`action="/auth/link/github/remove">\s*<input type="hidden" ` +
	`name="form_token" value="([^"]+)">\s*<input type="hidden" name="account" value="([^"]+)">`)

// removeForm is what b's link page's removal form posts, as Ursula through the
// proxy: its token and the account the page shows.
func (r *rig) removeForm(b signedIn) url.Values {
	r.t.Helper()

	page := r.do(http.MethodGet, "/auth/link/github", both(b, "tok-ursula"))
	m := removeFormIn.FindStringSubmatch(page.Body.String())
	if page.Code != http.StatusOK || m == nil {
		r.t.Fatalf("the link page's removal form: %d %s", page.Code, page.Body)
	}

	return url.Values{"form_token": {m[1]}, "account": {m[2]}}
}

// beginLink posts the link page's form from b, coming through the proxy as
// Ursula, and answers the sealed sign-in cookie and the state GitHub is sent
// with.
func (r *rig) beginLink(b signedIn) (*http.Cookie, string) {
	r.t.Helper()

	const token = "tok-ursula"

	start := r.doForm("/auth/link/github?return=/jobs", url.Values{"form_token": {r.linkForm(b)}},
		func(req *http.Request) {
			both(b, token)(req)
			req.Header.Set("Origin", origin)
		})
	if start.Code != http.StatusSeeOther || !strings.HasPrefix(start.Header().Get("Location"),
		"https://github.test/login/oauth/authorize?") {
		r.t.Fatalf("the link's start: %d %s %s", start.Code, start.Header().Get("Location"), start.Body)
	}

	return cookiesOf(start)["__Host-billet-signin"], mustQuery(r.t, start.Header().Get("Location")).Get("state")
}

// finishLink is GitHub sending b's browser back with state, carrying token.
func (r *rig) finishLink(b signedIn, token string, signin *http.Cookie, state string) *httptest.ResponseRecorder {
	return r.do(http.MethodGet, "/auth/github/callback?code=the-code&state="+url.QueryEscape(state),
		func(req *http.Request) {
			both(b, token)(req)
			req.AddCookie(signin)
		})
}

// linkOf is the link the store holds for a subject of the proxy's issuer.
func (r *rig) linkOf(subject string) (GitHubLink, bool) {
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	l, ok := r.store.links[[2]string{accessIssuer, subject}]

	return l, ok
}

// A PERSON THE PROXY SIGNED IN LINKS THEIR GITHUB ACCOUNT FROM THEIR SESSION:
// GitHub proves it, the link is written, the grant the unlinked identity held
// ends with its requests, the session's next request carries the link, and a
// restart and a later sign-in both carry it from the ledger.
func TestAPersonAProxySignedInLinksTheirGitHubAccount(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")

	waiting := make(chan *httptest.ResponseRecorder, 1)
	go func() { waiting <- r.do(http.MethodGet, "/api/v1/wait", both(b, "tok-ursula")) }()
	select {
	case <-r.api.entered:
	case rec := <-waiting:
		t.Fatalf("the held-open request was refused: %d %s", rec.Code, rec.Body)
	case <-time.After(10 * time.Second):
		t.Fatal("the held-open request never reached the API")
	}

	signin, state := r.beginLink(b)
	cb := r.finishLink(b, "tok-ursula", signin, state)
	if cb.Code != http.StatusSeeOther || cb.Header().Get("Location") != origin+"/jobs" {
		t.Fatalf("the link's callback: %d %s %s", cb.Code, cb.Header().Get("Location"), cb.Body)
	}

	if l, ok := r.linkOf("u-1"); !ok || l != (GitHubLink{ID: 1001, Login: "octocat"}) {
		t.Fatalf("the link = %+v, %v; want octocat (1001), lower-cased", l, ok)
	}

	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("a request the unlinked grant authorised did not end when the link replaced it")
	}

	who := whoIs(t, r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")).Result())
	if who["github"] != "octocat" || who["github_id"] != float64(1001) || who["subject"] != "u-1" {
		t.Errorf("after the link the session is %v; want Ursula counting as octocat (1001)", who)
	}

	r.restart(t.Context(), r.clock.Now)
	who = whoIs(t, r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")).Result())
	if who["github"] != "octocat" {
		t.Errorf("after a restart the session is %v; want the link read from its row", who)
	}

	later := r.proxySignIn("tok-ursula")
	who = whoIs(t, r.do(http.MethodGet, "/api/v1/who", both(later, "tok-ursula")).Result())
	if who["github"] != "octocat" {
		t.Errorf("a later sign-in is %v; want it carrying the link", who)
	}
}

// AN ISSUER'S SESSION'S GRANT FOLLOWS ITS ROW: a grant held for the session that
// names another GitHub person than the row (one a request built before a link
// committed, or a link finishing out of order) is ended, with what it ran, and
// rebuilt from the row at the next request; and turning linking off for the
// issuer ends a linked grant the same way, the session going on as nobody at
// GitHub.
func TestAnIssuersGrantFollowsItsRow(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	signin, state := r.beginLink(b)
	if rec := r.finishLink(b, "tok-ursula", signin, state); rec.Code != http.StatusSeeOther {
		t.Fatalf("the link: %d %s", rec.Code, rec.Body)
	}
	id := r.store.byHash[webauth.Secret(b.session).Hash()].ID

	// A STALE GRANT, as a request racing the link would have rebuilt from the row
	// before it committed, held where the session's grant is kept.
	stale := webauth.NewGrant(r.srv.base, webauth.Principal{Kind: webauth.KindOIDC, Issuer: accessIssuer,
		Subject: "u-1", SessionID: id}, webauth.NewScope(nil, []string{"acme/infra"}), r.clock.Now().Add(time.Hour))
	r.srv.hold(id, &live{grant: stale, checkedAt: r.clock.Now()})

	who := whoIs(t, r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")).Result())
	if who["github"] != "octocat" || stale.Holds() {
		t.Errorf("a request beside a stale grant is %v, the stale grant holding %v; want the row's link, and the "+
			"stale grant ended", who, stale.Holds())
	}

	held := r.srv.live[id].grant
	r.srv.opts.Issuers[1].LinkGitHub = false
	who = whoIs(t, r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")).Result())
	if who["github"] != "" || who["subject"] != "u-1" || held.Holds() {
		t.Errorf("with linking turned off the session is %v, the linked grant holding %v; want nobody at GitHub "+
			"and the linked grant ended", who, held.Holds())
	}
}

// A LINK THAT CANNOT BE PROVED WRITES NOTHING: its start without a session, from
// a GitHub person, from another origin or without the session's token; its
// callback under another session or one that ended; GitHub refusing the code; a
// person who sees nothing served; an account another identity linked; and a
// ledger that cannot keep it.
func TestALinkThatCannotBeProvedWritesNothing(t *testing.T) {
	t.Parallel()

	t.Run("its start", func(t *testing.T) {
		t.Parallel()

		r := newProxyRig(t)
		b := r.proxySignIn("tok-ursula")
		gh := r.signIn()
		other := r.proxySignIn("tok-ursula")
		form := url.Values{"form_token": {r.linkForm(b)}}
		othersForm := url.Values{"form_token": {r.linkForm(other)}}

		for name, tc := range map[string]struct {
			form   url.Values
			edit   func(*http.Request)
			status int
			says   string
		}{
			"no session": {form, func(req *http.Request) {
				req.Header.Set(proxyHeader, "tok-ursula")
				req.Header.Set("Origin", origin)
			}, http.StatusUnauthorized, "sign in, or present"},
			"a GitHub person": {nil, func(req *http.Request) {
				gh.send(req)
				req.Header.Set("Origin", origin)
				req.Header.Set(webauth.CSRFHeader, gh.csrf)
			}, http.StatusForbidden, "a GitHub person is already themselves"},
			"no origin": {form, both(b, "tok-ursula"), http.StatusForbidden, "Origin is not this control plane's"},
			"another origin": {form, originOf(b, "https://evil.example"), http.StatusForbidden,
				"Origin is not this control plane's"},
			"no token": {nil, originOf(b, origin), http.StatusForbidden, "is not its session's"},
			"another standing session's token": {othersForm, originOf(b, origin), http.StatusForbidden,
				"is not its session's"},
			"a bearer token":       {form, bearerAnd(b), http.StatusBadRequest, "never with a bearer token"},
			"the session's header": {nil, csrfOf(b), http.StatusSeeOther, ""},
		} {
			rec := r.doForm("/auth/link/github", tc.form, tc.edit)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.says) {
				t.Errorf("%s: %d %s; want %d saying %q", name, rec.Code, rec.Body, tc.status, tc.says)
			}
		}
		if _, ok := r.linkOf("u-1"); ok {
			t.Error("a start wrote a link")
		}
	})

	for name, tc := range map[string]struct {
		prepare func(*rig, signedIn)
		status  int
		code    string
	}{
		"GitHub refusing the code": {func(r *rig, _ signedIn) {
			r.gh.set(func(f *fakeGitHub) { f.lastChallenge = "another" })
		}, http.StatusForbidden, "forbidden"},
		"a person who sees nothing served": {func(r *rig, _ signedIn) {
			r.gh.set(func(f *fakeGitHub) { f.repos = []string{"globex/x"} })
		}, http.StatusForbidden, "forbidden"},
		"an account another identity linked": {func(r *rig, _ signedIn) {
			r.store.mu.Lock()
			r.store.links[[2]string{accessIssuer, "u-2"}] = GitHubLink{ID: 1001, Login: "octocat"}
			r.store.mu.Unlock()
		}, http.StatusConflict, "conflict"},
		"a session that ended": {func(r *rig, b signedIn) {
			if _, err := r.store.End(t.Context(), r.store.byHash[webauth.Secret(b.session).Hash()].ID, EndRevoked,
				"root"); err != nil {
				t.Fatal(err)
			}
		}, http.StatusUnauthorized, "unauthenticated"},
		"a session revoked after GitHub answered": {func(r *rig, b signedIn) {
			id := r.store.byHash[webauth.Secret(b.session).Hash()].ID
			r.store.beforeWrite = func() {
				if _, err := r.store.End(t.Context(), id, EndRevoked, "root"); err != nil {
					t.Error(err)
				}
			}
		}, http.StatusUnauthorized, "unauthenticated"},
		"a ledger that cannot keep it": {func(r *rig, _ signedIn) {
			r.store.mu.Lock()
			r.store.linkErr = errors.New("the ledger is away")
			r.store.mu.Unlock()
		}, http.StatusServiceUnavailable, "unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newProxyRig(t)
			b := r.proxySignIn("tok-ursula")
			signin, state := r.beginLink(b)
			tc.prepare(r, b)

			rec := r.finishLink(b, "tok-ursula", signin, state)
			if rec.Code != tc.status || codeOf(rec) != tc.code {
				t.Errorf("%d %s; want %d %s", rec.Code, rec.Body, tc.status, tc.code)
			}
			if tc.status == http.StatusUnauthorized && r.grantOf(r.sessionIDOf(b)) != nil {
				t.Error("the ledger said the session no longer stands, and its grant is still held")
			}
			if _, ok := r.linkOf("u-1"); ok {
				t.Error("a link was written")
			}
		})
	}

	t.Run("its callback under another session of the same person", func(t *testing.T) {
		t.Parallel()

		r := newProxyRig(t)
		first := r.proxySignIn("tok-ursula")
		second := r.proxySignIn("tok-ursula")
		signin, state := r.beginLink(first)
		before := r.gh.asked()

		rec := r.finishLink(second, "tok-ursula", signin, state)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "another session") {
			t.Errorf("a callback under the person's other session: %d %s", rec.Code, rec.Body)
		}
		if r.gh.asked() != before {
			t.Errorf("GitHub was asked %d times about a callback under another session", r.gh.asked()-before)
		}
		if _, ok := r.linkOf("u-1"); ok {
			t.Error("a link was written")
		}
	})

	t.Run("its callback under another session", func(t *testing.T) {
		t.Parallel()

		r := newProxyRig(t)
		ursula := r.proxySignIn("tok-ursula")
		victor := r.proxySignIn("tok-victor")
		signin, state := r.beginLink(ursula)

		rec := r.finishLink(victor, "tok-victor", signin, state)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "another session") {
			t.Errorf("a callback under another session: %d %s", rec.Code, rec.Body)
		}
		if _, ok := r.linkOf("u-1"); ok {
			t.Error("a link was written for the session that began it")
		}
		if _, ok := r.linkOf("u-2"); ok {
			t.Error("a link was written for the session that came back")
		}
	})
}

// originOf, bearerAnd and csrfOf are b's request through the proxy with an
// Origin, with a bearer token too, and as the app sends it, its CSRF token in
// the header.
func originOf(b signedIn, o string) func(*http.Request) {
	return func(req *http.Request) {
		both(b, "tok-ursula")(req)
		req.Header.Set("Origin", o)
	}
}

func bearerAnd(b signedIn) func(*http.Request) {
	return func(req *http.Request) {
		originOf(b, origin)(req)
		req.Header.Set("Authorization", "Bearer x.y.z")
	}
}

func csrfOf(b signedIn) func(*http.Request) {
	return func(req *http.Request) {
		originOf(b, origin)(req)
		req.Header.Set(webauth.CSRFHeader, b.csrf)
	}
}

// LINKING IS SERVED ONLY WHERE IT CAN HAPPEN: with no issuer allowing it there is
// no route, and a person whose issuer does not allow it is refused.
func TestLinkingIsServedOnlyWhereItCanHappen(t *testing.T) {
	t.Parallel()

	plain := newRig(t, nil)
	if rec := plain.do(http.MethodGet, "/auth/link/github", nil); rec.Code != http.StatusNotFound {
		t.Errorf("the link page with no issuer allowing links: %d %s", rec.Code, rec.Body)
	}

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.srv.opts.Issuers[1].LinkGitHub = false
	if rec := r.do(http.MethodGet, "/auth/link/github", both(b, "tok-ursula")); rec.Code != http.StatusForbidden {
		t.Errorf("the link page for an issuer not allowing links: %d %s", rec.Code, rec.Body)
	}
}

// THE LINK PAGE QUOTES NOTHING AS MARKUP: a name the issuer wrote is escaped.
func TestTheLinkPageEscapesWhatTheIssuerWrote(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens["tok-mallory"] = oidc.Claims{Subject: "u-3", Name: `<script>alert(1)</script>`,
			Expiry: r.clock.Now().Add(time.Hour)}
	})
	b := r.proxySignIn("tok-mallory")

	page := r.do(http.MethodGet, "/auth/link/github", both(b, "tok-mallory"))
	if page.Code != http.StatusOK || strings.Contains(page.Body.String(), "<script>") ||
		!strings.Contains(page.Body.String(), "&lt;script&gt;") {
		t.Errorf("the link page: %d %s", page.Code, page.Body)
	}
}

// UNLINKING ENDS EVERY SESSION OF THE PERSON, this one included, and clears its
// cookies; a person with no link has nothing removed.
func TestUnlinkingEndsEverySessionOfThePerson(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")

	if rec := r.doForm("/auth/link/github/remove?account=1001", nil, csrfOf(b)); rec.Code != http.StatusNotFound {
		t.Errorf("unlinking with no link: %d %s", rec.Code, rec.Body)
	}

	signin, state := r.beginLink(b)
	if rec := r.finishLink(b, "tok-ursula", signin, state); rec.Code != http.StatusSeeOther {
		t.Fatalf("the link: %d %s", rec.Code, rec.Body)
	}
	other := r.proxySignIn("tok-ursula")

	if rec := r.doForm("/auth/link/github/remove?account=1001", nil, originOf(b, origin)); rec.Code != http.StatusForbidden {
		t.Errorf("unlinking without the session's token: %d %s", rec.Code, rec.Body)
	}

	// A SESSION ENDED AFTER THE EDGE CHECKED IT, before the ledger ran the unlink,
	// removes nothing: the ledger asks again.
	otherID := r.store.byHash[webauth.Secret(other.session).Hash()].ID
	r.store.beforeWrite = func() {
		if _, err := r.store.End(t.Context(), otherID, EndRevoked, "root"); err != nil {
			t.Error(err)
		}
	}
	if rec := r.doForm("/auth/link/github/remove?account=1001", nil, csrfOf(other)); rec.Code != http.StatusUnauthorized {
		t.Errorf("unlinking from a session revoked meanwhile: %d %s; want it refused", rec.Code, rec.Body)
	}
	r.store.beforeWrite = nil
	if _, ok := r.linkOf("u-1"); !ok {
		t.Fatal("an unlink from a session revoked meanwhile removed the link")
	}

	// A THIRD SESSION OF THE PERSON, standing and working until the unlink, which
	// must end it too.
	third := r.proxySignIn("tok-ursula")
	if rec := r.do(http.MethodGet, "/api/v1/who", both(third, "tok-ursula")); rec.Code != http.StatusOK {
		t.Fatalf("the person's third session before the unlink: %d %s", rec.Code, rec.Body)
	}

	rec := r.doForm("/auth/link/github/remove", r.removeForm(b), originOf(b, origin))
	if rec.Code != http.StatusNoContent || !cleared(rec) {
		t.Fatalf("unlinking: %d %s; want 204 and both cookies cleared", rec.Code, rec.Body)
	}
	if _, ok := r.linkOf("u-1"); ok {
		t.Error("the link is still kept")
	}
	for name, s := range map[string]signedIn{"the session that unlinked": b, "another of the person's": third} {
		if rec := r.do(http.MethodGet, "/api/v1/who", both(s, "tok-ursula")); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s after the unlink: %d %s; want it ended", name, rec.Code, rec.Body)
		}
	}
}

// A SIGN-IN WHOSE LINK CANNOT BE READ IS REFUSED, never made as somebody nobody
// at GitHub; and nothing is written for it.
func TestASignInWhoseLinkCannotBeReadIsRefused(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	r.store.mu.Lock()
	r.store.linkReadErr = errors.New("the ledger is away")
	r.store.mu.Unlock()

	rec := r.do(http.MethodGet, "/auth/oidc/access/start", through("tok-ursula"))
	if rec.Code != http.StatusServiceUnavailable || r.store.created != 0 {
		t.Errorf("a sign-in whose link could not be read: %d %s, %d written", rec.Code, rec.Body, r.store.created)
	}
}

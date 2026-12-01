package edge

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/oidc"
	"github.com/junioryono/billet/internal/webauth"
)

// sessionIDOf is the id of the session b holds.
func (r *rig) sessionIDOf(b signedIn) string {
	r.t.Helper()

	r.store.mu.Lock()
	defer r.store.mu.Unlock()

	return r.store.byHash[webauth.Secret(b.session).Hash()].ID
}

// linkInLedger is a link committed for Ursula's session id and seen through by
// this process, as a callback does once GitHub proved the account.
func (r *rig) linkInLedger(id string) {
	r.t.Helper()

	if _, err := r.store.Link(r.t.Context(), NewLink{Issuer: accessIssuer, Subject: "u-1",
		GitHub: GitHubLink{ID: 1001, Login: "octocat"}, SessionID: id}); err != nil {
		r.t.Fatalf("Link: %v", err)
	}
	r.srv.relinked(id)
}

// A ROW READ BEFORE A LINK BUILDS NOTHING: a request that read the session's row
// before a link committed neither installs the unlinked identity after it nor
// ends a grant a later request built from the newer row; it reads the row again,
// and is served as the linked person.
func TestARowReadBeforeALinkBuildsNothing(t *testing.T) {
	t.Parallel()

	t.Run("with no grant held", func(t *testing.T) {
		t.Parallel()

		r := newProxyRig(t)
		b := r.proxySignIn("tok-ursula")
		id := r.sessionIDOf(b)
		r.srv.drop(id)

		r.store.mu.Lock()
		r.store.afterRead = func() { r.linkInLedger(id) }
		r.store.mu.Unlock()

		who := whoIs(t, r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")).Result())
		if who["github"] != "octocat" {
			t.Errorf("a request that read the row before the link is %v; want the linked person", who)
		}
	})

	t.Run("with a fresher grant held", func(t *testing.T) {
		t.Parallel()

		r := newProxyRig(t)
		b := r.proxySignIn("tok-ursula")
		id := r.sessionIDOf(b)

		var fresh *webauth.Grant
		r.store.mu.Lock()
		r.store.afterRead = func() {
			r.linkInLedger(id)
			if rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")); rec.Code != http.StatusOK {
				t.Errorf("the later request: %d %s", rec.Code, rec.Body)
			}
			r.srv.mu.Lock()
			fresh = r.srv.live[id].grant
			r.srv.mu.Unlock()
		}
		r.store.mu.Unlock()

		who := whoIs(t, r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")).Result())
		if who["github"] != "octocat" {
			t.Errorf("the request that read the row before the link is %v; want the linked person", who)
		}
		if fresh == nil || !fresh.Holds() || fresh.Principal.LinkedLogin != "octocat" {
			t.Errorf("the grant the later request built from the newer row = %+v; want it holding, linked", fresh)
		}
	})
}

// A GRANT A LINK ENDS WHILE A REQUEST IS BEING AUTHENTICATED says nothing of the
// session: the request reads the row again and is served as the linked person,
// and the browser keeps its cookies.
func TestALinkLandingMidRequestKeepsTheBrowsersCookies(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	id := r.sessionIDOf(b)
	r.proxy.set(func(f *tokenIssuer) { f.during = func() { r.linkInLedger(id) } })

	rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula"))
	if rec.Code != http.StatusOK || len(cookiesOf(rec)) != 0 {
		t.Fatalf("a request a link landed under: %d %s, cookies %v; want it served, the cookies kept", rec.Code,
			rec.Body, cookiesOf(rec))
	}
	if who := whoIs(t, rec.Result()); who["github"] != "octocat" {
		t.Errorf("the request a link landed under is %v; want the linked person", who)
	}
}

// A LINK WHOSE WRITE WAS NOT CONFIRMED MAY HAVE COMMITTED: what the session's
// grant was running ends as for a link made, the answer says it could not be
// confirmed, and the next request reads the row to learn which.
func TestALinkWhoseWriteWasNotConfirmedEndsTheOldGrant(t *testing.T) {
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
	r.store.mu.Lock()
	r.store.linkAppliedErr = errors.New("the commit's answer was lost")
	r.store.mu.Unlock()

	rec := r.finishLink(b, "tok-ursula", signin, state)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "could not be confirmed") {
		t.Errorf("a link whose write was not confirmed: %d %s", rec.Code, rec.Body)
	}
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("what the unlinked grant was running went on after a link that may have committed")
	}

	who := whoIs(t, r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")).Result())
	if who["github"] != "octocat" {
		t.Errorf("the next request after the unconfirmed link is %v; want what the row holds, the link", who)
	}
}

// A REQUEST ENDS WITH THE PROXY'S TOKEN IT CAME THROUGH: one admitted on a token
// that expires sooner than the session ends then, while the session and its
// grant go on.
func TestARequestEndsWithTheProxysTokenItCameThrough(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	id := r.sessionIDOf(b)
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens["tok-brief"] = oidc.Claims{Subject: "u-1", Expiry: time.Now().Add(1500 * time.Millisecond)}
	})

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- r.do(http.MethodGet, "/api/v1/wait", both(b, "tok-brief")) }()
	select {
	case <-r.api.entered:
	case rec := <-done:
		t.Fatalf("the request on the brief token was refused: %d %s", rec.Code, rec.Body)
	case <-time.After(10 * time.Second):
		t.Fatal("the request on the brief token never reached the API")
	}

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a request went on past the expiry of the proxy's token it came through")
	}

	r.srv.mu.Lock()
	l := r.srv.live[id]
	r.srv.mu.Unlock()
	if l == nil || !l.grant.Holds() || !r.store.only().EndedAt.IsZero() {
		t.Error("the session or its grant ended with one request's token")
	}
}

// AN EXPIRED TOKEN SAYS NOTHING OF WHOSE THE COOKIE IS: one naming another person
// but past its expiry is refused as a token no longer good, and the browser's
// cookies are kept.
func TestAnExpiredTokenOfAnotherPersonClearsNothing(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens["tok-victor-stale"] = oidc.Claims{Subject: "u-2", Expiry: r.clock.Now().Add(-30 * time.Second)}
	})

	rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-victor-stale"))
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "not one its issuer vouches for") ||
		len(cookiesOf(rec)) != 0 {
		t.Errorf("an expired token of another person: %d %s, cookies %v; want it refused, the cookies kept",
			rec.Code, rec.Body, cookiesOf(rec))
	}
}

// A START FROM A BROWSER ALREADY SIGNED IN AS THE SAME PERSON WRITES NOTHING, and
// one past the ledger's bound on a person's sessions is refused as too many;
// another person's token beside the cookie signs that person in.
func TestAStartReusesTheBrowsersSessionAndIsBounded(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")

	again := r.do(http.MethodGet, "/auth/oidc/access/start?return=/jobs", both(b, "tok-ursula"))
	if again.Code != http.StatusSeeOther || again.Header().Get("Location") != origin+"/jobs" || r.store.created != 1 ||
		len(cookiesOf(again)) != 0 {
		t.Errorf("a start from a browser signed in as the same person: %d, %d written, cookies %v; want it sent "+
			"on with nothing written", again.Code, r.store.created, cookiesOf(again))
	}

	other := r.do(http.MethodGet, "/auth/oidc/access/start", both(b, "tok-victor"))
	if other.Code != http.StatusSeeOther || r.store.created != 2 {
		t.Errorf("another person's token beside the cookie: %d, %d written; want a session of theirs", other.Code,
			r.store.created)
	}

	r.store.mu.Lock()
	r.store.createErr = ErrTooManySessions
	r.store.mu.Unlock()
	bounded := r.do(http.MethodGet, "/auth/oidc/access/start", through("tok-ursula"))
	if bounded.Code != http.StatusTooManyRequests || codeOf(bounded) != "too_many_sessions" {
		t.Errorf("a start past the bound: %d %s; want too many sessions", bounded.Code, bounded.Body)
	}
}

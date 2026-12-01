package edge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/github"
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

// linkInLedger is a link of Ursula's to octocat committed from session id and
// seen through by this process, as a callback does once GitHub proved the
// account.
func (r *rig) linkInLedger(id string) {
	r.t.Helper()

	r.linkAs(id, GitHubLink{ID: 1001, Login: "octocat"})
	r.srv.relinked(accessIssuer, "u-1", GitHubLink{ID: 1001, Login: "octocat"})
}

// linkAs commits a link of Ursula's from session id, and nothing more: the
// callback has not yet seen it through.
func (r *rig) linkAs(id string, account GitHubLink) {
	r.t.Helper()

	if _, err := r.store.Link(r.t.Context(), NewLink{Issuer: accessIssuer, Subject: "u-1", GitHub: account,
		SessionID: id}); err != nil {
		r.t.Fatalf("Link: %v", err)
	}
}

// signedInAs is the browser a test recorded for session id.
func (r *rig) signedInAs(id string) signedIn {
	r.t.Helper()

	b, ok := r.browsers[id]
	if !ok {
		r.t.Fatalf("no browser recorded for session %s", id)
	}

	return b
}

// grantOf is the grant this process holds for session id, nil for none.
func (r *rig) grantOf(id string) *webauth.Grant {
	r.srv.mu.Lock()
	defer r.srv.mu.Unlock()

	if l, ok := r.srv.live[id]; ok {
		return l.grant
	}

	return nil
}

// holdOpen starts a request on b through Ursula's token that the API holds open until
// its context ends, and waits for it to arrive; the channel answers when it is
// over.
func (r *rig) holdOpen(b signedIn) chan *httptest.ResponseRecorder {
	r.t.Helper()

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- r.do(http.MethodGet, "/api/v1/wait", both(b, "tok-ursula")) }()
	select {
	case <-r.api.entered:
	case rec := <-done:
		r.t.Fatalf("the held-open request was refused: %d %s", rec.Code, rec.Body)
	case <-time.After(10 * time.Second):
		r.t.Fatal("the held-open request never reached the API")
	}

	return done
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

	// BETWEEN THE COMMIT AND THE CALLBACK SEEING IT: a request that read the row
	// after the commit builds the linked grant while the generation has not moved;
	// one that read it before must not end that grant and reinstall the old
	// identity, and the callback, seeing the link through, keeps the grant that
	// already counts as the account.
	t.Run("with a grant built before the callback saw the commit", func(t *testing.T) {
		t.Parallel()

		r := newProxyRig(t)
		b := r.proxySignIn("tok-ursula")
		id := r.sessionIDOf(b)

		var fresh *webauth.Grant
		r.store.mu.Lock()
		r.store.afterRead = func() {
			r.linkAs(id, GitHubLink{ID: 1001, Login: "octocat"})
			if rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")); rec.Code != http.StatusOK {
				t.Errorf("the request after the commit: %d %s", rec.Code, rec.Body)
			}
			fresh = r.grantOf(id)
		}
		r.store.mu.Unlock()

		who := whoIs(t, r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")).Result())
		if who["github"] != "octocat" {
			t.Errorf("the request that read the row before the commit is %v; want the linked person", who)
		}
		if fresh == nil || !fresh.Holds() || r.grantOf(id) != fresh {
			t.Fatalf("the grant built from the committed row was replaced or ended by a request that read the row " +
				"before the commit")
		}

		r.srv.relinked(accessIssuer, "u-1", GitHubLink{ID: 1001, Login: "octocat"})
		if !fresh.Holds() {
			t.Error("the callback, seeing the link through, ended a grant that already counts as the account")
		}
	})
}

// A ROW READ BEFORE A REVOCATION BUILDS NOTHING: a request that read a standing
// row and resumed after an unlink, or an end this process wrote, is refused,
// never served from what the row said before, whether or not a grant was held.
func TestARowReadBeforeARevocationBuildsNothing(t *testing.T) {
	t.Parallel()

	for name, revoke := range map[string]func(r *rig, id string){
		"an unlink": func(r *rig, id string) {
			if _, _, err := r.store.Unlink(r.t.Context(), accessIssuer, "u-1", id, time.Time{}, 1001); err != nil {
				r.t.Errorf("Unlink: %v", err)
			}
			r.srv.unlinked(accessIssuer, "u-1")
		},
		"an end": func(r *rig, id string) {
			if _, err := r.store.End(r.t.Context(), id, EndRevoked, "root"); err != nil {
				r.t.Errorf("End: %v", err)
			}
			r.srv.ended(id)
		},
		"a sign-out": func(r *rig, id string) {
			b := r.signedInAs(id)
			if rec := r.do(http.MethodPost, "/auth/sign-out", func(req *http.Request) {
				both(b, "tok-ursula")(req)
				req.Header.Set("Origin", origin)
				req.Header.Set(webauth.CSRFHeader, b.csrf)
			}); rec.Code != http.StatusNoContent {
				r.t.Errorf("signing out: %d %s", rec.Code, rec.Body)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newProxyRig(t)
			b := r.proxySignIn("tok-ursula")
			id := r.sessionIDOf(b)
			r.browsers[id] = b
			r.linkInLedger(id) // which leaves no grant held: the next request builds one

			r.store.mu.Lock()
			r.store.afterRead = func() { revoke(r, id) }
			r.store.mu.Unlock()

			rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula"))
			if rec.Code != http.StatusUnauthorized || r.grantOf(id) != nil {
				t.Errorf("a request that read the row before %s: %d %s, grant %v; want it refused, nothing held",
					name, rec.Code, rec.Body, r.grantOf(id))
			}
		})
	}
}

// AN ENDED SESSION'S COOKIE REPLAYED INVALIDATES NOTHING: requests on a session
// that already ended, as many as arrive while another person's row is read, keep
// no one else's grant from being built.
func TestAnEndedSessionsCookieKeepsNoOneElseOut(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	old := r.proxySignIn("tok-victor")
	if rec := r.do(http.MethodPost, "/auth/sign-out", func(req *http.Request) {
		both(old, "tok-victor")(req)
		req.Header.Set("Origin", origin)
		req.Header.Set(webauth.CSRFHeader, old.csrf)
	}); rec.Code != http.StatusNoContent {
		t.Fatalf("signing the old session out: %d %s", rec.Code, rec.Body)
	}

	b := r.proxySignIn("tok-ursula")
	id := r.sessionIDOf(b)
	r.srv.drop(id) // the next request builds the grant, as the first after a restart does

	r.store.mu.Lock()
	r.store.onRead.hash = webauth.Secret(b.session).Hash()
	r.store.onRead.run = func() {
		for range 5 {
			if rec := r.do(http.MethodGet, "/api/v1/who", both(old, "tok-victor")); rec.Code !=
				http.StatusUnauthorized {
				t.Errorf("a request on the ended session: %d %s", rec.Code, rec.Body)
			}
		}
	}
	r.store.mu.Unlock()

	if rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")); rec.Code != http.StatusOK {
		t.Errorf("a person's request while an ended session's cookie was replayed: %d %s; want it served", rec.Code,
			rec.Body)
	}
}

// THE SAME ACCOUNT UNDER A NEW LOGIN ends what every other session of the person
// was running under the old one, and each is then served under the new.
func TestARenameEndsWhatTheOtherSessionsRan(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	first := r.proxySignIn("tok-ursula")
	r.linkInLedger(r.sessionIDOf(first))
	second := r.proxySignIn("tok-ursula")
	if who := whoIs(t, r.do(http.MethodGet, "/api/v1/who", both(second, "tok-ursula")).Result()); who["github"] !=
		"octocat" {
		t.Fatalf("the person's second session before the rename is %v", who)
	}

	waiting := r.holdOpen(second)
	r.linkAs(r.sessionIDOf(first), GitHubLink{ID: 1001, Login: "mona"})
	r.srv.relinked(accessIssuer, "u-1", GitHubLink{ID: 1001, Login: "mona"})
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("a request on another session went on under the login the account gave up")
	}

	if who := whoIs(t, r.do(http.MethodGet, "/api/v1/who", both(second, "tok-ursula")).Result()); who["github"] !=
		"mona" {
		t.Errorf("the person's second session after the rename is %v; want mona", who)
	}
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

// A LINK WHOSE WRITE WAS NOT CONFIRMED MAY HAVE COMMITTED, and a read beside the
// writer may not see it yet: the session ends, with whatever its grant was
// running, the browser's cookies go, and the person signs in again to a session
// whose row says which.
func TestALinkWhoseWriteWasNotConfirmedEndsTheSession(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	id := r.sessionIDOf(b)
	waiting := r.holdOpen(b)

	signin, state := r.beginLink(b)
	r.store.mu.Lock()
	r.store.linkAppliedErr = errors.New("the commit's answer was lost")
	r.store.mu.Unlock()

	rec := r.finishLink(b, "tok-ursula", signin, state)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "could not be confirmed") ||
		!cleared(rec) {
		t.Errorf("a link whose write was not confirmed: %d %s; want 503 and both cookies cleared", rec.Code, rec.Body)
	}
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("what the session's grant was running went on after a link that may have committed")
	}

	r.store.mu.Lock()
	ended := r.store.byID[id].EndedAt
	r.store.mu.Unlock()
	if ended.IsZero() || r.grantOf(id) != nil {
		t.Error("the session whose link could not be confirmed still stands, or its grant is still held")
	}
	if rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")); rec.Code != http.StatusUnauthorized {
		t.Errorf("the session's next request: %d %s; want it refused", rec.Code, rec.Body)
	}
}

// A SESSION WHOSE LINK COULD NOT BE CONFIRMED IS NOT SERVED AGAIN even when its
// end could not be written either; what the person's other sessions ran ends
// with it, none of them is served until a write ordered behind the link's
// succeeds, and then each is rebuilt from its row; and a sign-in from the same
// browser is given a new session, never sent back to the barred one.
func TestAnUnconfirmedLinkWhoseEndFailedServesNothing(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	r.srv.settleEvery = 20 * time.Millisecond
	b := r.proxySignIn("tok-ursula")
	r.linkInLedger(r.sessionIDOf(b))
	other := r.proxySignIn("tok-ursula")
	waiting := r.holdOpen(other)

	signin, state := r.beginLink(b)
	r.store.mu.Lock()
	r.store.linkAppliedErr = errors.New("the commit's answer was lost")
	r.store.endErr = errors.New("the ledger is away")
	r.store.mu.Unlock()

	rec := r.finishLink(b, "tok-ursula", signin, state)
	if rec.Code != http.StatusServiceUnavailable || !cleared(rec) {
		t.Fatalf("a link whose write and end both failed: %d %s; want 503 and the cookies cleared", rec.Code,
			rec.Body)
	}
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("a request on the person's other session went on after a link that may have renamed it")
	}

	if rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")); rec.Code != http.StatusUnauthorized {
		t.Errorf("the barred session's next request: %d %s; want it refused though its row stands", rec.Code,
			rec.Body)
	}
	if rec := r.do(http.MethodGet, "/api/v1/who", both(other, "tok-ursula")); rec.Code !=
		http.StatusServiceUnavailable || len(cookiesOf(rec)) != 0 {
		t.Errorf("the person's other session while the link is unsettled: %d %s; want 503, the cookies kept",
			rec.Code, rec.Body)
	}

	before := r.store.created
	again := r.do(http.MethodGet, "/auth/oidc/access/start", func(req *http.Request) {
		both(b, "tok-ursula")(req)
		req.AddCookie(&http.Cookie{Name: "__Host-billet-csrf", Value: b.csrf})
	})
	if again.Code != http.StatusSeeOther || r.store.created != before+1 {
		t.Errorf("a sign-in from the barred session's browser: %d, %d written; want a new session", again.Code,
			r.store.created-before)
	}

	r.store.mu.Lock()
	r.store.endErr = nil
	r.store.mu.Unlock()
	deadline := time.Now().Add(10 * time.Second)
	for {
		rec := r.do(http.MethodGet, "/api/v1/who", both(other, "tok-ursula"))
		if rec.Code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the person's other session after the end could be written: %d %s; want it rebuilt",
				rec.Code, rec.Body)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A GITHUB READ CUT SHORT BY THE PROXY'S TOKEN EXPIRING is the token's expiry,
// a 401 that keeps the session, never GitHub being away.
func TestAGitHubReadCutShortByTheProxysTokenIsTheTokens(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens["tok-brief"] = oidc.Claims{Subject: "u-1", Expiry: time.Now().Add(1500 * time.Millisecond)}
	})
	signin, state := r.beginLink(b)
	r.gh.mu.Lock()
	r.gh.stall = true
	r.gh.mu.Unlock()

	rec := r.finishLink(b, "tok-brief", signin, state)
	set := cookiesOf(rec)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "not one its issuer vouches for") ||
		set["__Host-billet-session"] != nil {
		t.Errorf("a callback whose GitHub read the token's expiry cut short: %d %s, cookies %v; want 401, the "+
			"session's cookies kept", rec.Code, rec.Body, set)
	}
	if _, ok := r.linkOf("u-1"); ok {
		t.Error("a link was written")
	}
}

// AN UNLINK IS HELD TO THE PROXY LIKE ANY REQUEST: it changes the person's account
// and reaches every session of theirs, so a request past the proxy, one the
// issuer cannot vouch for just now, and another person's token are each refused.
func TestAnUnlinkIsHeldToTheProxyLikeAnyRequest(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.linkInLedger(r.sessionIDOf(b))

	victor := r.do(http.MethodPost, "/auth/link/github/remove?account=1001", func(req *http.Request) {
		both(b, "tok-victor")(req)
		req.Header.Set("Origin", origin)
		req.Header.Set(webauth.CSRFHeader, b.csrf)
	})
	if victor.Code != http.StatusUnauthorized || !cleared(victor) {
		t.Errorf("an unlink with another person's token: %d %s; want it refused and the cookies cleared",
			victor.Code, victor.Body)
	}
	if _, ok := r.linkOf("u-1"); !ok {
		t.Fatal("another person's token removed the link")
	}

	past := r.do(http.MethodPost, "/auth/link/github/remove?account=1001", func(req *http.Request) {
		b.send(req)
		req.Header.Set("Origin", origin)
		req.Header.Set(webauth.CSRFHeader, b.csrf)
	})
	if past.Code != http.StatusUnauthorized || !strings.Contains(past.Body.String(), "come through it") {
		t.Errorf("an unlink past the proxy: %d %s; want it refused", past.Code, past.Body)
	}
	if _, ok := r.linkOf("u-1"); !ok {
		t.Fatal("a request past the proxy removed the link")
	}

	unlink := func(req *http.Request) {
		both(b, "tok-ursula")(req)
		req.Header.Set("Origin", origin)
		req.Header.Set(webauth.CSRFHeader, b.csrf)
	}
	r.proxy.set(func(f *tokenIssuer) { f.err = oidc.ErrUnavailable })
	if rec := r.do(http.MethodPost, "/auth/link/github/remove?account=1001", unlink); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("an unlink while the issuer cannot be asked: %d %s; want 503", rec.Code, rec.Body)
	}
	if _, ok := r.linkOf("u-1"); !ok {
		t.Fatal("an unlink the issuer could not vouch for removed the link")
	}

	r.proxy.set(func(f *tokenIssuer) { f.err = nil })
	if rec := r.do(http.MethodPost, "/auth/link/github/remove?account=1001", unlink); rec.Code != http.StatusNoContent {
		t.Errorf("an unlink through the proxy: %d %s; want it done", rec.Code, rec.Body)
	}
	if _, ok := r.linkOf("u-1"); ok {
		t.Error("the link is still there")
	}
}

// AN UNLINK WHOSE OUTCOME IS NOT KNOWN ends what every session of the person was
// running, and says it could not be confirmed.
func TestAnUnconfirmedUnlinkEndsWhatThePersonRan(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	first := r.proxySignIn("tok-ursula")
	r.linkInLedger(r.sessionIDOf(first))
	second := r.proxySignIn("tok-ursula")
	waiting := r.holdOpen(second)

	r.store.mu.Lock()
	r.store.unlinkAppliedErr = errors.New("the commit's answer was lost")
	r.store.mu.Unlock()

	rec := r.doForm("/auth/link/github/remove?account=1001", nil, csrfOf(first))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "could not be confirmed") {
		t.Errorf("an unlink whose outcome is unknown: %d %s", rec.Code, rec.Body)
	}
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("a request on another session of the person went on after an unlink that may have committed")
	}
}

// AN END SEEN FOR THE FIRST TIME, with no grant held, still keeps a request that
// read the row before it from building one: the watch's first sight of an end
// another process wrote is recorded.
func TestTheFirstSightOfAnEndIsRecorded(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	id := r.sessionIDOf(b)
	r.srv.drop(id) // no grant held: the next request builds one
	r.srv.mu.Lock()
	delete(r.srv.seen, id)
	r.srv.mu.Unlock()

	r.store.mu.Lock()
	r.store.afterRead = func() {
		if _, err := r.store.End(t.Context(), id, EndRevoked, "root"); err != nil {
			t.Errorf("End: %v", err)
		}
		r.srv.drop(id) // as the watch does on seeing an end another process wrote
	}
	r.store.mu.Unlock()

	rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula"))
	if rec.Code != http.StatusUnauthorized || r.grantOf(id) != nil {
		t.Errorf("a request that read the row before the end was first seen: %d %s; want it refused, nothing held",
			rec.Code, rec.Body)
	}
}

// AN END SEEN AGAIN RECORDS NOTHING: signing an ended session out again, or the
// watch seeing an end again, moves no one's generation.
func TestAnEndSeenAgainRecordsNothing(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	signOut := func(req *http.Request) {
		both(b, "tok-ursula")(req)
		req.Header.Set("Origin", origin)
		req.Header.Set(webauth.CSRFHeader, b.csrf)
	}
	if rec := r.do(http.MethodPost, "/auth/sign-out", signOut); rec.Code != http.StatusNoContent {
		t.Fatalf("signing out: %d %s", rec.Code, rec.Body)
	}

	before := r.srv.generation()
	for range 3 {
		if rec := r.do(http.MethodPost, "/auth/sign-out", signOut); rec.Code != http.StatusNoContent {
			t.Fatalf("signing out again: %d %s", rec.Code, rec.Body)
		}
		r.srv.drop(r.sessionIDOf(b))
	}
	if after := r.srv.generation(); after != before {
		t.Errorf("signing out again moved the generation from %d to %d; want it unmoved", before, after)
	}
}

// A LINK IS NOT BEGUN ONCE THE PROXY'S TOKEN LAPSED WHILE ITS FORM WAS READ: a
// slow body cannot stretch a token past its expiry into a GitHub flow.
func TestALinkIsNotBegunPastItsTokenAfterTheForm(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens["tok-brief"] = oidc.Claims{Subject: "u-1", Expiry: r.clock.Now().Add(time.Minute)}
	})

	rec := r.do(http.MethodPost, "/auth/link/github", func(req *http.Request) {
		both(b, "tok-brief")(req)
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Body = io.NopCloser(&slowBody{r: strings.NewReader("form_token=" + r.srv.linkFormToken(r.sessionIDOf(b))),
			before: func() { r.clock.advance(2 * time.Minute) }})
	})
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "not one its issuer vouches for") {
		t.Errorf("a link start whose token lapsed while its form was read: %d %s; want it refused", rec.Code,
			rec.Body)
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("a GitHub flow was begun: %s", loc)
	}
}

// slowBody runs before once, as its first read begins: what passes while a
// request's body is read.
type slowBody struct {
	r      io.Reader
	before func()
}

func (b *slowBody) Read(p []byte) (int, error) {
	if b.before != nil {
		b.before()
		b.before = nil
	}

	return b.r.Read(p)
}

// A LINK REACHING THE LEDGER AFTER THE PROXY'S TOKEN IT CAME THROUGH EXPIRED
// writes nothing, and keeps the browser's cookies.
func TestALinkPastItsProxyTokenWritesNothing(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens["tok-brief"] = oidc.Claims{Subject: "u-1", Expiry: r.clock.Now().Add(time.Minute)}
	})
	signin, state := r.beginLink(b)
	r.store.mu.Lock()
	r.store.beforeWrite = func() { r.clock.advance(2 * time.Minute) }
	r.store.mu.Unlock()

	rec := r.finishLink(b, "tok-brief", signin, state)
	set := cookiesOf(rec)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "not one its issuer vouches for") ||
		set["__Host-billet-session"] != nil || set["__Host-billet-csrf"] != nil {
		t.Errorf("a link past its token: %d %s, cookies %v; want it refused, the session's cookies kept", rec.Code,
			rec.Body, set)
	}
	if _, ok := r.linkOf("u-1"); ok {
		t.Error("a link was written past the proxy's token it came through")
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

	// THE REQUEST IS ADMITTED, then ends with the token: what the wait handler saw
	// is read once the request is over, so a slow machine where the token had
	// already lapsed on arrival cannot be mistaken for a refusal, nor pass as one.
	brief := time.Now().Add(3 * time.Second)
	r.proxy.set(func(f *tokenIssuer) { f.tokens["tok-brief"] = oidc.Claims{Subject: "u-1", Expiry: brief} })
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- r.do(http.MethodGet, "/api/v1/wait", both(b, "tok-brief")) }()
	select {
	case rec := <-done:
		if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusServiceUnavailable {
			t.Fatalf("the request on the brief token was refused: %d %s", rec.Code, rec.Body)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("a request went on past the expiry of the proxy's token it came through")
	}
	select {
	case e := <-r.api.deadlines:
		if !e.deadline.Equal(brief) || e.over {
			t.Errorf("the request entered with deadline %v, over %v; want the token's expiry %v, not yet over",
				e.deadline, e.over, brief)
		}
	default:
		t.Fatal("the request on the brief token never reached the API")
	}

	r.srv.mu.Lock()
	l := r.srv.live[id]
	r.srv.mu.Unlock()
	if l == nil || !l.grant.Holds() || !r.store.only().EndedAt.IsZero() {
		t.Error("the session or its grant ended with one request's token")
	}
}

// A TOKEN THAT LAPSED AFTER IT WAS VERIFIED ADMITS NOTHING: no handler starts on
// a request whose proxy token is already over, and the cookies are kept.
func TestATokenThatLapsedSinceItWasVerifiedAdmitsNothing(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	// The verifier's clock a minute behind the deadline's: the token passes its
	// check and is over by the time the request would start.
	r.clock.advance(-time.Minute)
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens["tok-lapsed"] = oidc.Claims{Subject: "u-1", Expiry: time.Now().Add(-time.Second)}
	})

	rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-lapsed"))
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "not one its issuer vouches for") ||
		len(cookiesOf(rec)) != 0 {
		t.Errorf("a request on a token over before it started: %d %s, cookies %v; want it refused, the cookies kept",
			rec.Code, rec.Body, cookiesOf(rec))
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
	withCSRF := func(csrf string) func(*http.Request) {
		return func(req *http.Request) {
			both(b, "tok-ursula")(req)
			req.AddCookie(&http.Cookie{Name: "__Host-billet-csrf", Value: csrf})
		}
	}

	again := r.do(http.MethodGet, "/auth/oidc/access/start?return=/jobs", withCSRF(b.csrf))
	if again.Code != http.StatusSeeOther || again.Header().Get("Location") != origin+"/jobs" || r.store.created != 1 ||
		len(cookiesOf(again)) != 0 {
		t.Errorf("a start from a browser signed in as the same person: %d, %d written, cookies %v; want it sent "+
			"on with nothing written", again.Code, r.store.created, cookiesOf(again))
	}

	// A BROWSER WITHOUT ITS CSRF COOKIE, or with another, could never act in the
	// session it holds, and is given a new one.
	for name, edit := range map[string]func(*http.Request){
		"no CSRF cookie":      both(b, "tok-ursula"),
		"another CSRF cookie": withCSRF(strings.Repeat("A", len(b.csrf))),
	} {
		before := r.store.created
		rec := r.do(http.MethodGet, "/auth/oidc/access/start", edit)
		if rec.Code != http.StatusSeeOther || r.store.created != before+1 || cookiesOf(rec)["__Host-billet-csrf"] == nil {
			t.Errorf("a start with %s: %d, %d written, cookies %v; want a new session with its CSRF cookie", name,
				rec.Code, r.store.created-before, cookiesOf(rec))
		}
	}

	before := r.store.created
	other := r.do(http.MethodGet, "/auth/oidc/access/start", func(req *http.Request) {
		withCSRF(b.csrf)(req)
		req.Header.Set(proxyHeader, "tok-victor")
	})
	if other.Code != http.StatusSeeOther || r.store.created != before+1 {
		t.Errorf("another person's token beside the cookies: %d, %d written; want a session of theirs", other.Code,
			r.store.created-before)
	}

	// A ROW THAT COULD NOT BE READ says nothing of whether the browser's session is
	// one to send it back to: the start is refused as could-not-tell, nothing is
	// written, and the cookies stay.
	r.store.mu.Lock()
	r.store.readErr = errors.New("ledger busy")
	r.store.mu.Unlock()
	before = r.store.created
	if rec := r.do(http.MethodGet, "/auth/oidc/access/start", withCSRF(b.csrf)); rec.Code !=
		http.StatusServiceUnavailable || r.store.created != before || len(cookiesOf(rec)) != 0 {
		t.Errorf("a start whose browser's session could not be read: %d, %d written, cookies %v; want 503, nothing "+
			"written, the cookies kept", rec.Code, r.store.created-before, cookiesOf(rec))
	}

	r.store.mu.Lock()
	r.store.readErr = nil
	r.store.createErr = ErrTooManySessions
	r.store.mu.Unlock()
	bounded := r.do(http.MethodGet, "/auth/oidc/access/start", through("tok-ursula"))
	if bounded.Code != http.StatusTooManyRequests || codeOf(bounded) != "too_many_sessions" {
		t.Errorf("a start past the bound: %d %s; want too many sessions", bounded.Code, bounded.Body)
	}
}

// AN UNLINK ENDS WHAT EVERY SESSION OF THE PERSON WAS RUNNING, at once: a request
// held open on another of their sessions ends with the unlink, not when a watch
// next looks.
func TestAnUnlinkEndsWhatEverySessionOfThePersonRan(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	first := r.proxySignIn("tok-ursula")
	r.linkInLedger(r.sessionIDOf(first))
	second := r.proxySignIn("tok-ursula")
	waiting := r.holdOpen(second)

	if rec := r.doForm("/auth/link/github/remove?account=1001", nil, csrfOf(first)); rec.Code != http.StatusNoContent {
		t.Fatalf("unlinking: %d %s", rec.Code, rec.Body)
	}
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("a request on another session of the person went on after the unlink")
	}
}

// AN ORDINARY BROWSER SIGN-IN THROUGH AN ISSUER THAT LETS ITS PEOPLE LINK carries
// the link its subject made, read with the session's write, and keeps seeing
// the issuer's grant alone.
func TestAnOrdinaryIssuerSignInCarriesTheLink(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)
	r.srv.opts.Issuers[0].LinkGitHub = true
	first := r.signInOIDC()
	if _, err := r.store.Link(t.Context(), NewLink{Issuer: "https://idp.example.com", Subject: "u-1",
		GitHub: GitHubLink{ID: 1001, Login: "octocat"}, SessionID: r.sessionIDOf(first)}); err != nil {
		t.Fatalf("Link: %v", err)
	}

	second := r.signInOIDC()
	who := whoIs(t, r.do(http.MethodGet, "/api/v1/who", second.send).Result())
	if who["github"] != "octocat" || fmt.Sprint(who["repositories"]) != "[acme/infra]" {
		t.Errorf("a later ordinary sign-in of the linked person is %v; want octocat, seeing the issuer's grant alone",
			who)
	}
}

// A PERSON WITH SEVERAL SESSIONS WHOSE LINK COULD NOT BE CONFIRMED is settled only
// once the end of every one of them is written: with one written and the other
// not, they stay unsettled and their sessions unserved; with both, they settle.
func TestAPersonIsSettledOnlyOnceEverySessionIsEnded(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	r.srv.settleEvery = 10 * time.Millisecond
	first, second := r.proxySignIn("tok-ursula"), r.proxySignIn("tok-ursula")
	a, b := r.sessionIDOf(first), r.sessionIDOf(second)

	r.store.mu.Lock()
	r.store.endFails = map[string]bool{a: true, b: true}
	r.store.mu.Unlock()
	expires := r.clock.Now().Add(time.Hour)
	r.srv.unknownOutcome(a, accessIssuer, "u-1", expires)
	r.srv.unknownOutcome(b, accessIssuer, "u-1", expires)

	endedOf := func(id string) bool {
		r.store.mu.Lock()
		defer r.store.mu.Unlock()

		return !r.store.byID[id].EndedAt.IsZero()
	}
	waitFor := func(what string, cond func() bool) {
		deadline := time.Now().Add(10 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("never: %s", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	r.store.mu.Lock()
	delete(r.store.endFails, a)
	r.store.mu.Unlock()
	waitFor("the first session's end written", func() bool { return endedOf(a) })
	if !r.srv.isUnsettled(accessIssuer, "u-1") {
		t.Fatal("the person was settled with their second session's end still unwritten")
	}

	r.store.mu.Lock()
	delete(r.store.endFails, b)
	r.store.mu.Unlock()
	waitFor("the person settled", func() bool { return !r.srv.isUnsettled(accessIssuer, "u-1") })
	if !endedOf(b) {
		t.Error("the person was settled with the second session's end never written")
	}
}

// A SIBLING ASKING WHILE THE FIRST END IS STILL BEING WRITTEN is not served: the
// person is unsettled before any write is tried, not once one has failed.
func TestASiblingIsNotServedWhileTheFirstEndIsWritten(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.linkInLedger(r.sessionIDOf(b))
	other := r.proxySignIn("tok-ursula")

	signin, state := r.beginLink(b)
	asked := make(chan int, 1)
	r.store.mu.Lock()
	r.store.linkAppliedErr = errors.New("the commit's answer was lost")
	r.store.beforeEnd = func() {
		asked <- r.do(http.MethodGet, "/api/v1/who", both(other, "tok-ursula")).Code
	}
	r.store.mu.Unlock()

	if rec := r.finishLink(b, "tok-ursula", signin, state); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("a link whose outcome is unknown: %d %s", rec.Code, rec.Body)
	}
	select {
	case code := <-asked:
		if code != http.StatusServiceUnavailable {
			t.Errorf("a sibling asking while the first end was written: %d; want 503", code)
		}
	default:
		t.Error("no end was tried before the answer")
	}
}

// AN UNLINK PAST ITS PROXY TOKEN REMOVES NOTHING, whether the token lapsed while
// its form was read or while it waited for the writer.
func TestAnUnlinkPastItsProxyTokenRemovesNothing(t *testing.T) {
	t.Parallel()

	for name, late := range map[string]func(r *rig, req *http.Request){
		"while its form was read": func(r *rig, req *http.Request) {
			// A FORM, which carries its token in the body the edge must read.
			req.Header.Del(webauth.CSRFHeader)
			req.URL.RawQuery = "" // the account is the form's
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			session := r.store.byHash[webauth.Secret(cookieValue(req, "__Host-billet-session")).Hash()].ID
			req.Body = io.NopCloser(&slowBody{r: strings.NewReader("form_token=" +
				url.QueryEscape(r.srv.linkFormToken(removePurpose(session, "1001"))) + "&account=1001"),
				before: func() { r.clock.advance(2 * time.Minute) }})
		},
		"while it waited for the writer": func(r *rig, _ *http.Request) {
			r.store.mu.Lock()
			r.store.beforeWrite = func() { r.clock.advance(2 * time.Minute) }
			r.store.mu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newProxyRig(t)
			b := r.proxySignIn("tok-ursula")
			r.linkInLedger(r.sessionIDOf(b))
			r.proxy.set(func(f *tokenIssuer) {
				f.tokens["tok-brief"] = oidc.Claims{Subject: "u-1", Expiry: r.clock.Now().Add(time.Minute)}
			})

			rec := r.do(http.MethodPost, "/auth/link/github/remove?account=1001", func(req *http.Request) {
				both(b, "tok-brief")(req)
				req.Header.Set("Origin", origin)
				req.Header.Set(webauth.CSRFHeader, b.csrf)
				late(r, req)
			})
			set := cookiesOf(rec)
			if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "not one its issuer vouches for") ||
				set["__Host-billet-session"] != nil {
				t.Errorf("an unlink past its token: %d %s, cookies %v; want it refused, the cookies kept", rec.Code,
					rec.Body, set)
			}
			if _, ok := r.linkOf("u-1"); !ok {
				t.Error("an unlink past its token removed the link")
			}
			r.store.mu.Lock()
			asked := r.store.unlinks
			r.store.mu.Unlock()
			if name == "while its form was read" && asked != 0 {
				t.Errorf("the store was asked %d times for an unlink the edge itself should have refused", asked)
			}
		})
	}
}

// AN INVALIDATION PRUNED IS STILL HONOURED: once the record of invalidations is
// pruned of what is older than its window, a reading that began before the newest
// pruned is treated as concerned, never as a reading nothing touched.
func TestAPrunedInvalidationIsStillHonoured(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	row := &Session{ID: "the-reader", Issuer: accessIssuer, Subject: "u-1"}

	r.srv.mu.Lock()
	gen := r.srv.gen
	r.srv.invalidate(row.ID, "")
	// UP TO THE SIZE AT WHICH IT IS PRUNED, so the next, a window later, prunes.
	for n := range invalidationsKept - 1 {
		r.srv.invalidate(fmt.Sprintf("other-%d", n), "")
	}
	r.srv.mu.Unlock()

	r.clock.advance(2 * invalidationsFor)
	r.srv.mu.Lock()
	r.srv.invalidate("the-last", "")
	_, kept := r.srv.invalidated["session\x00"+row.ID]
	concerned := r.srv.invalidatedSince(gen, row)
	r.srv.mu.Unlock()

	if kept {
		t.Fatal("nothing past its window was pruned; the test proves nothing")
	}
	if !concerned {
		t.Error("a reading that began before a pruned invalidation of its own session is treated as untouched")
	}
}

// A LARGE REVOCATION KEEPS NO UNRELATED READER OUT: thousands of ends recorded
// while another person's row is read, on every read of it, leave that person's
// request served.
func TestALargeRevocationKeepsNoUnrelatedReaderOut(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.srv.drop(r.sessionIDOf(b)) // the next request builds the grant

	batch := 0
	r.store.mu.Lock()
	r.store.onRead.hash = webauth.Secret(b.session).Hash()
	r.store.onRead.run = func() {
		batch++
		for n := range 5000 {
			r.srv.ended(fmt.Sprintf("%08x%024x", batch, n))
		}
	}
	r.store.mu.Unlock()

	if rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")); rec.Code != http.StatusOK {
		t.Errorf("a person's request during a large revocation of others: %d %s; want it served", rec.Code,
			rec.Body)
	}
}

// cookieValue is the value of the request's cookie of that name, empty for none.
func cookieValue(req *http.Request, name string) string {
	c, err := req.Cookie(name)
	if err != nil {
		return ""
	}

	return c.Value
}

// A LINK IS NOT WRITTEN FOR A PERSON UNSETTLED WHILE GITHUB WAS ASKED, by either
// of two means, each shown alone: GitHub's reads end with the grant, and the
// write is admitted under the edge's lock while the grant still holds.
func TestALinkIsNotWrittenForAPersonUnsettledMeanwhile(t *testing.T) {
	t.Parallel()

	t.Run("GitHub's read ends with the grant", func(t *testing.T) {
		t.Parallel()

		r := newProxyRig(t)
		b := r.proxySignIn("tok-ursula")
		other := r.proxySignIn("tok-ursula")
		signin, state := r.beginLink(b)

		listing := make(chan struct{}, 1)
		r.gh.mu.Lock()
		r.gh.stall, r.gh.listing = true, listing
		r.gh.mu.Unlock()
		r.store.mu.Lock()
		r.store.endErr = errors.New("the ledger is away")
		r.store.mu.Unlock()

		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- r.finishLink(b, "tok-ursula", signin, state) }()
		select {
		case <-listing:
		case <-time.After(10 * time.Second):
			t.Fatal("the callback never asked GitHub")
		}
		r.srv.unknownOutcome(r.sessionIDOf(other), accessIssuer, "u-1", r.clock.Now().Add(time.Hour))

		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("GitHub's read went on after the grant it was made under ended")
		}
		if _, ok := r.linkOf("u-1"); ok {
			t.Error("a link was written")
		}
	})

	t.Run("the write is admitted under the lock", func(t *testing.T) {
		t.Parallel()

		r := newProxyRig(t)
		b := r.proxySignIn("tok-ursula")
		signin, state := r.beginLink(b)

		gate, listing := make(chan struct{}), make(chan struct{}, 1)
		var release sync.Once
		r.gh.mu.Lock()
		r.gh.gate, r.gh.listing = gate, listing
		r.gh.mu.Unlock()

		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- r.finishLink(b, "tok-ursula", signin, state) }()
		t.Cleanup(func() {
			release.Do(func() { close(gate) })
			<-done
		})
		select {
		case <-listing:
		case <-time.After(10 * time.Second):
			t.Fatal("the callback never asked GitHub")
		}
		// MARKED UNSETTLED, THE GRANT STILL HOLDING: the moment unknownOutcome leaves
		// between its lock and the grants it ends.
		r.srv.mu.Lock()
		r.srv.unsettled = map[string]map[string]bool{subjectKey(accessIssuer, "u-1"): {"another": true}}
		r.srv.mu.Unlock()
		release.Do(func() { close(gate) })

		var rec *httptest.ResponseRecorder
		select {
		case rec = <-done:
			done <- rec // for the cleanup's join
		case <-time.After(10 * time.Second):
			t.Fatal("the callback never answered")
		}
		r.store.mu.Lock()
		asked := r.store.linksAsked
		r.store.mu.Unlock()
		if rec.Code != http.StatusServiceUnavailable || asked != 0 || len(cookiesOf(rec)) != 1 {
			t.Errorf("a callback for a person unsettled, its grant holding: %d %s, %d links asked, cookies %v; "+
				"want 503, none asked, only the sign-in cookie spent", rec.Code, rec.Body, asked, cookiesOf(rec))
		}
	})
}

// A GRANT ENDED WHILE A FORM WAS READ IS A REQUEST TO MAKE AGAIN: a rename on
// another session ends it while the session stands, so the browser keeps its
// cookies.
func TestAGrantEndedDuringAFormKeepsTheCookies(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.linkInLedger(r.sessionIDOf(b))
	if rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")); rec.Code != http.StatusOK {
		t.Fatalf("the session before: %d %s", rec.Code, rec.Body)
	}

	rec := r.do(http.MethodPost, "/auth/link/github", func(req *http.Request) {
		both(b, "tok-ursula")(req)
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Body = io.NopCloser(&slowBody{r: strings.NewReader("form_token=" + r.srv.linkFormToken(r.sessionIDOf(b))),
			before: func() { r.srv.relinked(accessIssuer, "u-1", GitHubLink{ID: 1001, Login: "mona"}) }})
	})
	if rec.Code != http.StatusServiceUnavailable || len(cookiesOf(rec)) != 0 {
		t.Errorf("a link start whose grant ended while its form was read: %d %s, cookies %v; want 503, the "+
			"cookies kept", rec.Code, rec.Body, cookiesOf(rec))
	}
}

// A SESSION THAT EXPIRED WHILE ITS ROW WAS READ IS NOT THE ONE A PROXY'S SIGN-IN
// SENDS A BROWSER BACK TO: reuse is judged by a clock read after the row.
func TestAStartReusesNoSessionThatExpiredWhileRead(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens["tok-later"] = oidc.Claims{Subject: "u-1", Expiry: r.clock.Now().Add(48 * time.Hour)}
	})
	r.store.mu.Lock()
	r.store.onRead.hash = webauth.Secret(b.session).Hash()
	r.store.onRead.run = func() { r.clock.advance(24 * time.Hour) }
	r.store.mu.Unlock()

	before := r.store.created
	rec := r.do(http.MethodGet, "/auth/oidc/access/start", func(req *http.Request) {
		both(b, "tok-later")(req)
		req.AddCookie(&http.Cookie{Name: "__Host-billet-csrf", Value: b.csrf})
	})
	if rec.Code != http.StatusSeeOther || r.store.created != before+1 {
		t.Errorf("a start whose session expired while its row was read: %d, %d written; want a new session",
			rec.Code, r.store.created-before)
	}
	// THE NEW SESSION STANDS, its expiry from the clock after the read.
	fresh := cookiesOf(rec)["__Host-billet-session"]
	r.store.mu.Lock()
	row := r.store.byHash[webauth.Secret(fresh.Value).Hash()]
	r.store.mu.Unlock()
	if row == nil || !row.standsAt(r.clock.Now()) || !row.ExpiresAt.After(row.CreatedAt) {
		t.Errorf("the session written = %+v; want it standing, expiring after it began", row)
	}
}

// THE RECORDS OF INVALIDATIONS AND OBSERVED ENDS ARE PRUNED BY TIME, whatever
// their sizes, and what is pruned still marks an older reading stale.
func TestTheRecordsArePrunedByTime(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	r.srv.mu.Lock()
	gen := r.srv.gen
	r.srv.invalidate("old", "")
	r.srv.sawEnd("old")
	r.srv.mu.Unlock()

	r.clock.advance(endsSeenFor + time.Minute)
	r.srv.pruneRecords()

	r.srv.mu.Lock()
	defer r.srv.mu.Unlock()
	if len(r.srv.invalidated) != 0 || len(r.srv.seen) != 0 {
		t.Errorf("after the windows passed, %d invalidations and %d ends are kept; want none",
			len(r.srv.invalidated), len(r.srv.seen))
	}
	if !r.srv.invalidatedSince(gen, &Session{ID: "old"}) {
		t.Error("a reading older than a pruned invalidation is treated as untouched")
	}
}

// A LINK IS ADMITTED ONLY FOR A SESSION NEITHER BARRED NOR OF A PERSON UNSETTLED,
// even while its grant still holds: the moment after unknownOutcome marks them
// and before it ends the grants it took.
func TestALinkIsAdmittedOnlyForASettledUnbarredSession(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	if rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")); rec.Code != http.StatusOK {
		t.Fatalf("the session: %d %s", rec.Code, rec.Body)
	}
	id := r.sessionIDOf(b)
	g := r.grantOf(id)
	if !r.srv.admitsLink(g) {
		t.Fatal("a settled, unbarred session's link was not admitted")
	}

	r.srv.mu.Lock()
	r.srv.unsettled = map[string]map[string]bool{subjectKey(accessIssuer, "u-1"): {"another": true}}
	r.srv.mu.Unlock()
	if !g.Holds() || r.srv.admitsLink(g) {
		t.Error("a link was admitted for a person unsettled, their grant still holding")
	}

	r.srv.mu.Lock()
	r.srv.unsettled = nil
	r.srv.barLocked(id, r.clock.Now().Add(time.Hour))
	r.srv.mu.Unlock()
	if !g.Holds() || r.srv.admitsLink(g) {
		t.Error("a link was admitted for a barred session, its grant still holding")
	}

	// TAKEN BY A RELINK UNDER THE LOCK, NOT YET ENDED: no longer the grant held.
	r.srv.mu.Lock()
	r.srv.barred = nil
	delete(r.srv.live, id)
	r.srv.mu.Unlock()
	if !g.Holds() || r.srv.admitsLink(g) {
		t.Error("a link was admitted on a grant this process no longer holds for the session")
	}
}

// AN UNLINK IS ADMITTED UNDER THE EDGE'S LOCK as a link's write is: for a person
// unsettled, their grant still holding, it is refused as one to make again, with
// the cookies kept and nothing asked of the store.
func TestAnUnlinkIsNotAdmittedForAPersonUnsettled(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.linkInLedger(r.sessionIDOf(b))

	rec := r.do(http.MethodPost, "/auth/link/github/remove", func(req *http.Request) {
		both(b, "tok-ursula")(req)
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Body = io.NopCloser(&slowBody{r: strings.NewReader("form_token=" +
			url.QueryEscape(r.srv.linkFormToken(removePurpose(r.sessionIDOf(b), "1001"))) + "&account=1001"),
			before: func() {
				r.srv.mu.Lock()
				r.srv.unsettled = map[string]map[string]bool{subjectKey(accessIssuer, "u-1"): {"another": true}}
				r.srv.mu.Unlock()
			}})
	})
	r.store.mu.Lock()
	asked := r.store.unlinks
	r.store.mu.Unlock()
	if rec.Code != http.StatusServiceUnavailable || len(cookiesOf(rec)) != 0 || asked != 0 {
		t.Errorf("an unlink for a person unsettled meanwhile: %d %s, cookies %v, %d unlinks asked; want 503, the "+
			"cookies kept, none asked", rec.Code, rec.Body, cookiesOf(rec), asked)
	}
	if _, ok := r.linkOf("u-1"); !ok {
		t.Error("the link was removed")
	}
}

// AN OLDER CALLBACK LEAVES A NEWER FLOW'S COOKIE: a callback whose state is not
// the one the browser now holds answers that it does not match, and the newer
// flow, begun in another tab, still finishes.
func TestAnOlderCallbackLeavesANewerFlowsCookie(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	_, older := r.beginLink(b)
	signin, newer := r.beginLink(b)

	stale := r.finishLink(b, "tok-ursula", signin, older)
	if stale.Code != http.StatusBadRequest || cookiesOf(stale)["__Host-billet-signin"] != nil {
		t.Errorf("an older flow's callback: %d %s, cookies %v; want 400 with the newer flow's cookie left alone",
			stale.Code, stale.Body, cookiesOf(stale))
	}
	if rec := r.finishLink(b, "tok-ursula", signin, newer); rec.Code != http.StatusSeeOther {
		t.Errorf("the newer flow's callback after an older one's: %d %s; want it to finish", rec.Code, rec.Body)
	}
}

// A PROXY TOKEN THAT EXPIRED WHILE THE BROWSER'S ROW WAS READ sends nobody back to
// a session: the incoming token is judged again, after the read.
func TestAStartIsRefusedWhenItsTokenExpiredWhileRead(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens["tok-brief"] = oidc.Claims{Subject: "u-1", Expiry: r.clock.Now().Add(time.Minute)}
	})
	r.store.mu.Lock()
	r.store.onRead.hash = webauth.Secret(b.session).Hash()
	r.store.onRead.run = func() { r.clock.advance(2 * time.Minute) }
	r.store.mu.Unlock()

	rec := r.do(http.MethodGet, "/auth/oidc/access/start", func(req *http.Request) {
		both(b, "tok-brief")(req)
		req.AddCookie(&http.Cookie{Name: "__Host-billet-csrf", Value: b.csrf})
	})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "already expired") {
		t.Errorf("a start whose token expired while its row was read: %d %s; want refused as expired", rec.Code,
			rec.Body)
	}
}

// AN ISSUER'S SESSION IS ADMITTED UNDER THE EDGE'S LOCK, LAST: a request whose
// person is marked unsettled while its proxy token is verified, the grant it was
// read with taken but not yet ended, reaches no handler; it is answered 503 with
// the cookies kept.
func TestARequestIsNotServedOncePersonIsUnsettledMidway(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	id := r.sessionIDOf(b)
	if rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")); rec.Code != http.StatusOK {
		t.Fatalf("the session before: %d %s", rec.Code, rec.Body)
	}

	r.proxy.set(func(f *tokenIssuer) {
		f.during = func() {
			// WHAT unknownOutcome DOES UNDER ITS LOCK, the grant not yet ended.
			r.srv.mu.Lock()
			r.srv.unsettled = map[string]map[string]bool{subjectKey(accessIssuer, "u-1"): {"another": true}}
			delete(r.srv.live, id)
			r.srv.mu.Unlock()
		}
	})

	rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula"))
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), `"subject"`) ||
		len(cookiesOf(rec)) != 0 {
		t.Errorf("a request whose person was unsettled while it was verified: %d %s, cookies %v; want 503 from no "+
			"handler, the cookies kept", rec.Code, rec.Body, cookiesOf(rec))
	}
}

// A LINK CALLBACK WHOSE GITHUB READ SUCCEEDED AS THE PROXY'S TOKEN EXPIRED is
// answered as the token's expiry, before what GitHub said is weighed.
func TestASuccessfulReadPastTheTokenIsTheTokens(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens["tok-brief"] = oidc.Claims{Subject: "u-1", Expiry: r.clock.Now().Add(time.Minute)}
	})
	signin, state := r.beginLink(b)
	// WHAT GITHUB SAYS WOULD OTHERWISE DECIDE: the account sees nothing served.
	r.gh.mu.Lock()
	r.gh.repos = []string{"initech/unserved"}
	r.gh.mu.Unlock()

	gate, listing := make(chan struct{}), make(chan struct{}, 1)
	var release sync.Once
	r.gh.mu.Lock()
	r.gh.gate, r.gh.listing = gate, listing
	r.gh.mu.Unlock()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- r.finishLink(b, "tok-brief", signin, state) }()
	t.Cleanup(func() {
		release.Do(func() { close(gate) })
		<-done
	})
	select {
	case <-listing:
	case <-time.After(10 * time.Second):
		t.Fatal("the callback never asked GitHub")
	}
	r.clock.advance(2 * time.Minute)
	release.Do(func() { close(gate) })

	select {
	case rec := <-done:
		done <- rec // for the cleanup's join
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "not one its issuer vouches for") {
			t.Errorf("a callback whose read succeeded past its token: %d %s; want the token's expiry", rec.Code,
				rec.Body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the callback never answered")
	}
}

// A SIGN-IN WHOSE EXPIRY HAS COME WHEN ITS SESSION IS WRITTEN is told to sign in
// again, never that the ledger is away.
func TestASignInExpiredAtItsWriteIsToldSo(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/auth/oidc/access/start", http.NoBody)
	p := webauth.Principal{Kind: webauth.KindOIDC, Issuer: accessIssuer, Subject: "u-1"}
	r.srv.startSession(rec, req, p, webauth.NewScope(nil, []string{"acme/infra"}), r.clock.Now(),
		github.UserToken{}, "/", r.clock.Now(), making{carryLink: true, byAssertion: true})
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "sign in again") ||
		r.store.created != 0 {
		t.Errorf("a sign-in whose expiry has come: %d %s, %d written; want 401, nothing written", rec.Code, rec.Body,
			r.store.created)
	}
}

// A BAR THAT HAS RUN OUT IS FORGOTTEN BY THE WATCH'S PASS, and inserting one
// walks nothing.
func TestARunOutBarIsForgotten(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	r.srv.mu.Lock()
	r.srv.barLocked("old", r.clock.Now().Add(time.Minute))
	r.srv.mu.Unlock()
	r.clock.advance(2 * time.Minute)
	r.srv.pruneRecords()

	r.srv.mu.Lock()
	defer r.srv.mu.Unlock()
	if _, ok := r.srv.barred["old"]; ok {
		t.Error("a bar that ran out was kept")
	}
}

// ANOTHER ROUTE'S CALLBACK LEAVES A FLOW'S COOKIE: a GitHub callback reached while
// the browser holds a link flow's cookie answers that it was not begun here, and
// the link flow still finishes.
func TestAnotherRoutesCallbackLeavesTheCookie(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	signin, state := r.beginLink(b)

	rec := r.do(http.MethodGet, "/auth/oidc/corp/callback?code=x&state="+url.QueryEscape(state),
		func(req *http.Request) { req.AddCookie(signin) })
	if cookiesOf(rec)["__Host-billet-signin"] != nil {
		t.Errorf("another route's callback cleared the link flow's cookie: %d %s", rec.Code, rec.Body)
	}
	if rec := r.finishLink(b, "tok-ursula", signin, state); rec.Code != http.StatusSeeOther {
		t.Errorf("the link flow after another route's callback: %d %s; want it to finish", rec.Code, rec.Body)
	}
}

// A GRANT TAKEN FROM THE EDGE WHILE ITS REQUEST WAS VERIFIED, not yet ended, is
// not the one the request is served on: the request reads its row again and is
// served as the row now says.
func TestARequestIsServedOnTheGrantHeldNow(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	id := r.sessionIDOf(b)
	if rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")); rec.Code != http.StatusOK {
		t.Fatalf("the session before: %d %s", rec.Code, rec.Body)
	}

	r.proxy.set(func(f *tokenIssuer) {
		f.during = func() {
			// A LINK COMMITTED, AND ITS GRANT TAKEN UNDER THE LOCK, not yet ended.
			r.linkAs(id, GitHubLink{ID: 1001, Login: "octocat"})
			r.srv.mu.Lock()
			r.srv.invalidate("", subjectKey(accessIssuer, "u-1"))
			delete(r.srv.live, id)
			r.srv.mu.Unlock()
		}
	})

	who := whoIs(t, r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")).Result())
	if who["github"] != "octocat" {
		t.Errorf("a request whose grant was taken while it was verified is %v; want the row's person now", who)
	}
}

// A PERSON UNSETTLED, OR A SESSION BARRED, WHILE A REQUEST IS VERIFIED is refused
// by the last admission alone, the grant still the one held: unsettled is a 503
// that keeps the cookies, barred a request to sign in again.
func TestTheLastAdmissionRefusesOnItsOwn(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		mark   func(r *rig, id string)
		status int
		clears bool
	}{
		"unsettled": {func(r *rig, _ string) {
			r.srv.unsettled = map[string]map[string]bool{subjectKey(accessIssuer, "u-1"): {"another": true}}
		}, http.StatusServiceUnavailable, false},
		"barred": {func(r *rig, id string) {
			r.srv.barLocked(id, r.clock.Now().Add(time.Hour))
		}, http.StatusUnauthorized, true},
		// BOTH, as unknownOutcome leaves its own session: the bar decides, as at the
		// first check, so the session is told one thing whichever check sees it.
		"barred and unsettled": {func(r *rig, id string) {
			r.srv.barLocked(id, r.clock.Now().Add(time.Hour))
			r.srv.unsettled = map[string]map[string]bool{subjectKey(accessIssuer, "u-1"): {id: true}}
		}, http.StatusUnauthorized, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newProxyRig(t)
			b := r.proxySignIn("tok-ursula")
			id := r.sessionIDOf(b)
			if rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")); rec.Code != http.StatusOK {
				t.Fatalf("the session before: %d %s", rec.Code, rec.Body)
			}
			r.proxy.set(func(f *tokenIssuer) {
				f.during = func() {
					r.srv.mu.Lock()
					tc.mark(r, id)
					r.srv.mu.Unlock()
				}
			})

			rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula"))
			if rec.Code != tc.status || strings.Contains(rec.Body.String(), `"subject"`) || cleared(rec) != tc.clears {
				t.Errorf("a request %s while verified: %d %s, cookies %v; want %d from no handler", name, rec.Code,
					rec.Body, cookiesOf(rec), tc.status)
			}
		})
	}
}

// A SIGN-IN WHOSE WRITE OUTLASTED ITS EXPIRY is told to sign in again, never that
// the ledger is away.
func TestASignInWhoseWriteOutlastedItIsToldSo(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens["tok-brief"] = oidc.Claims{Subject: "u-1", Expiry: r.clock.Now().Add(time.Minute)}
	})
	r.store.mu.Lock()
	r.store.duringCreate = func() { r.clock.advance(2 * time.Minute) }
	r.store.createErr = errors.New("context deadline exceeded")
	r.store.mu.Unlock()

	rec := r.do(http.MethodGet, "/auth/oidc/access/start", through("tok-brief"))
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "sign in again") {
		t.Errorf("a sign-in whose write outlasted its expiry: %d %s; want 401 sign in again", rec.Code, rec.Body)
	}
}

// A SIGN-IN WHOSE WRITE SUCCEEDED ONLY ONCE ITS EXPIRY HAD COME hands out no
// cookies: it is told to sign in again, and the browser keeps what it had.
func TestASignInWrittenPastItsExpiryHandsOutNothing(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	r.proxy.set(func(f *tokenIssuer) {
		f.tokens["tok-brief"] = oidc.Claims{Subject: "u-1", Expiry: r.clock.Now().Add(time.Minute)}
	})
	r.store.mu.Lock()
	r.store.duringCreate = func() { r.clock.advance(2 * time.Minute) }
	r.store.mu.Unlock()

	rec := r.do(http.MethodGet, "/auth/oidc/access/start", through("tok-brief"))
	if rec.Code != http.StatusUnauthorized || len(cookiesOf(rec)) != 0 {
		t.Errorf("a sign-in written past its expiry: %d %s, cookies %v; want 401, no cookies", rec.Code, rec.Body,
			cookiesOf(rec))
	}
}

// A REQUEST ITS CLIENT GAVE UP REACHES NO HANDLER.
func TestARequestGivenUpReachesNoHandler(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/wait", http.NoBody)
	both(b, "tok-ursula")(req)
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)

	select {
	case <-r.api.entered:
		t.Error("a request its client gave up reached the API")
	default:
	}
}

// A HEAD OF A ROUTE THAT SIGNS IN DOES NOTHING SIGNING IN DOES: it writes no
// session and spends no callback's code.
func TestAHeadSignsNobodyIn(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	if rec := r.do(http.MethodHead, "/auth/oidc/access/start", through("tok-ursula")); rec.Code !=
		http.StatusMethodNotAllowed || r.store.created != 0 || len(cookiesOf(rec)) != 0 {
		t.Errorf("a HEAD of a proxy's sign-in: %d, %d written, cookies %v; want 405, nothing", rec.Code,
			r.store.created, cookiesOf(rec))
	}

	b := r.proxySignIn("tok-ursula")
	signin, state := r.beginLink(b)
	head := r.do(http.MethodHead, "/auth/github/callback?code=a-code&state="+url.QueryEscape(state),
		func(req *http.Request) {
			both(b, "tok-ursula")(req)
			req.AddCookie(signin)
		})
	if head.Code != http.StatusMethodNotAllowed || len(cookiesOf(head)) != 0 {
		t.Errorf("a HEAD of the callback: %d, cookies %v; want 405, nothing", head.Code, cookiesOf(head))
	}
	if rec := r.finishLink(b, "tok-ursula", signin, state); rec.Code != http.StatusSeeOther {
		t.Errorf("the callback after a HEAD of it: %d %s; want it to finish", rec.Code, rec.Body)
	}
}

// A LINK'S PAGE SENDS ITS OWN ORIGIN, so its form can be posted, and keeps the
// edge's opener policy, since nothing opens it in a popup to keep a handle on.
func TestALinksPageKeepsTheEdgesOpenerPolicy(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	rec := r.do(http.MethodGet, "/auth/link/github", both(b, "tok-ursula"))
	if rec.Code != http.StatusOK || rec.Header().Get("Referrer-Policy") != "same-origin" ||
		rec.Header().Get("Cross-Origin-Opener-Policy") != "same-origin" {
		t.Errorf("the link page: %d, Referrer-Policy %q, Cross-Origin-Opener-Policy %q; want same-origin for both",
			rec.Code, rec.Header().Get("Referrer-Policy"), rec.Header().Get("Cross-Origin-Opener-Policy"))
	}
}

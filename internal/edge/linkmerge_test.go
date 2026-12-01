package edge

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/webauth"
)

// A LINK CALLBACK THAT LEARNS GITHUB ENDED AN ACCOUNT'S ACCESS acts on it as a
// sign-in does: every GitHub session of that account this process holds ends,
// whether GitHub refused the account's read or showed it nothing served.
func TestALinkCallbackActsOnALossOfAccess(t *testing.T) {
	t.Parallel()

	for name, lose := range map[string]func(r *rig){
		"the read refused": func(r *rig) {
			r.gh.mu.Lock()
			r.gh.visibleErr = github.ErrSignInAgain
			r.gh.mu.Unlock()
		},
		"nothing served": func(r *rig) {
			r.gh.mu.Lock()
			r.gh.repos = []string{"initech/unserved"}
			r.gh.mu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := newProxyRig(t)
			person := r.signIn() // octocat (1001), through GitHub
			if rec := r.do(http.MethodGet, "/api/v1/who", person.send); rec.Code != http.StatusOK {
				t.Fatalf("the GitHub person before: %d %s", rec.Code, rec.Body)
			}

			b := r.proxySignIn("tok-ursula")
			signin, state := r.beginLink(b)
			lose(r)
			if rec := r.finishLink(b, "tok-ursula", signin, state); rec.Code < 400 {
				t.Fatalf("a link GitHub refused: %d %s", rec.Code, rec.Body)
			}

			if rec := r.do(http.MethodGet, "/api/v1/who", person.send); rec.Code != http.StatusUnauthorized {
				t.Errorf("the GitHub person after a link callback learnt their loss of access: %d %s; want "+
					"them signed in again", rec.Code, rec.Body)
			}
		})
	}
}

// A LINK IS NOT WRITTEN FOR AN ACCOUNT WHOSE LOSS OF ACCESS WAS LEARNT while the
// callback asked GitHub, by any session.
func TestALinkIsNotWrittenForAnAccountLostMeanwhile(t *testing.T) {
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
	r.srv.githubLost(t.Context(), 1001, "github: another session learnt it")
	release.Do(func() { close(gate) })

	select {
	case rec := <-done:
		done <- rec // for the cleanup's join
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("a callback for an account lost meanwhile: %d %s; want 503", rec.Code, rec.Body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the callback never answered")
	}
	if _, ok := r.linkOf("u-1"); ok {
		t.Error("a link was written for an account whose loss of access was learnt meanwhile")
	}
}

// AN OLD REMOVAL FORM REMOVES NO NEWER LINK: a page shown while octocat was
// linked, posted after the person relinked to hubot, is answered that the link
// changed, and hubot's link and every session stand.
func TestAnOldRemovalFormRemovesNoNewerLink(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	id := r.sessionIDOf(b)
	r.linkInLedger(id)
	old := r.removeForm(b)

	r.linkAs(id, GitHubLink{ID: 2002, Login: "hubot"})
	r.srv.relinked(accessIssuer, "u-1", GitHubLink{ID: 2002, Login: "hubot"})

	rec := r.doForm("/auth/link/github/remove", old, originOf(b, origin))
	if rec.Code != http.StatusConflict || len(cookiesOf(rec)) != 0 {
		t.Errorf("an old removal form after a relink: %d %s, cookies %v; want 409, the cookies kept", rec.Code,
			rec.Body, cookiesOf(rec))
	}
	if l, ok := r.linkOf("u-1"); !ok || l.ID != 2002 {
		t.Errorf("the link after = %+v, %v; want hubot's kept", l, ok)
	}
	if who := whoIs(t, r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")).Result()); who["github"] != "hubot" {
		t.Errorf("the session after = %v; want it standing, as hubot", who)
	}
}

// A SIGN-IN WHOSE SEALED STATE A BROWSER WOULD DROP is refused before anyone is
// sent to GitHub.
func TestASignInTooLongToKeepIsRefusedBeforeGitHub(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	long := "/jobs?" + strings.Repeat("x", 5000)
	rec := r.do(http.MethodPost, "/auth/link/github?return="+url.QueryEscape(long), func(req *http.Request) {
		originOf(b, origin)(req)
		req.Header.Set(webauth.CSRFHeader, b.csrf)
	})
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" || cookiesOf(rec)["__Host-billet-signin"] != nil {
		t.Errorf("a link start too long to keep: %d %s, Location %q; want 400, nobody sent on", rec.Code, rec.Body,
			rec.Header().Get("Location"))
	}
}

// A HEAD OF THE GITHUB START sets no sign-in cookie, so it cannot take the place
// of one a flow in progress needs.
func TestAHeadOfTheGitHubStartSetsNothing(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	signin, state := r.beginLink(b)

	head := r.do(http.MethodHead, "/auth/github/start", nil)
	if head.Code != http.StatusMethodNotAllowed || cookiesOf(head)["__Host-billet-signin"] != nil {
		t.Errorf("a HEAD of the GitHub start: %d, cookies %v; want 405, none", head.Code, cookiesOf(head))
	}
	if rec := r.finishLink(b, "tok-ursula", signin, state); rec.Code != http.StatusSeeOther {
		t.Errorf("the link after a HEAD of the start: %d %s; want it to finish", rec.Code, rec.Body)
	}
}

// A LINK IS ADMITTED ONLY ON THE GRANT HELD NOW: a replacement installed under
// the session, while the old grant still holds, is admitted and the old is not.
func TestALinkIsAdmittedOnlyOnTheGrantHeldNow(t *testing.T) {
	t.Parallel()

	r := newProxyRig(t)
	b := r.proxySignIn("tok-ursula")
	if rec := r.do(http.MethodGet, "/api/v1/who", both(b, "tok-ursula")); rec.Code != http.StatusOK {
		t.Fatalf("the session: %d %s", rec.Code, rec.Body)
	}
	id := r.sessionIDOf(b)
	old := r.grantOf(id)

	replacement := &live{grant: webauth.NewGrant(t.Context(), old.Principal, old.Scope(), old.ExpiresAt)}
	r.srv.hold(id, replacement)

	if !old.Holds() || r.srv.admitsLink(old) {
		t.Error("a link was admitted on a grant replaced under the session, though it still holds")
	}
	if !r.srv.admitsLink(replacement.grant) {
		t.Error("a link was refused on the grant held now")
	}
}

// CONSENT IS A GITHUB SIGN-IN'S ALONE, never a linked issuer session's though it
// counts as a GitHub id, never beside a bearer token, and a session that no
// longer stands is cleared on its way to sign in again.
func TestConsentIsAGitHubSignInsAlone(t *testing.T) {
	t.Parallel()

	r := newTokenRig(t, nil)
	r.srv.opts.Issuers[0].LinkGitHub = true
	first := r.signInOIDC()
	if _, err := r.store.Link(t.Context(), NewLink{Issuer: "https://idp.example.com", Subject: "u-1",
		GitHub: GitHubLink{ID: 1001, Login: "octocat"}, SessionID: r.sessionIDOf(first)}); err != nil {
		t.Fatalf("Link: %v", err)
	}
	linked := r.signInOIDC()
	if who := whoIs(t, r.do(http.MethodGet, "/api/v1/who", linked.send).Result()); who["github_id"] != float64(1001) {
		t.Fatalf("the linked issuer session is %v; want it counting as GitHub id 1001", who)
	}

	client := r.register("x", "https://good.test/cb")
	a := newAuthorization(t, client, "https://good.test/cb", "")
	for route, target := range map[string]string{"code": "/oauth/authorize?" + a.values().Encode(),
		"device": "/oauth/device"} {
		if rec := r.do(http.MethodGet, target, linked.send); rec.Code != http.StatusForbidden {
			t.Errorf("a linked issuer session at the %s consent: %d; want 403", route, rec.Code)
		}
	}

	person := r.signIn()
	if rec := r.do(http.MethodGet, "/oauth/authorize?"+a.values().Encode(), func(req *http.Request) {
		person.send(req)
		req.Header.Set("Authorization", "Bearer another")
	}); rec.Code != http.StatusBadRequest {
		t.Errorf("consent with a bearer token beside the session: %d; want 400", rec.Code)
	}

	if _, err := r.store.End(t.Context(), r.sessionIDOf(person), EndRevoked, "root"); err != nil {
		t.Fatal(err)
	}
	rec := r.do(http.MethodGet, "/oauth/authorize?"+a.values().Encode(), person.send)
	if rec.Code != http.StatusFound || !cleared(rec) {
		t.Errorf("consent from a session that ended: %d, cookies %v; want sent to sign in, the cookies cleared",
			rec.Code, cookiesOf(rec))
	}
}

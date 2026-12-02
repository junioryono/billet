package alloc

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/workspace"
)

// viewRig is an allocator on a clock the test moves, with a started session of an
// application and a key of it carrying the live view's scope.
type viewRig struct {
	a       *Allocator
	now     *time.Time
	app     Application
	key     ApplicationKey
	session browser.Session
	compute workspace.Compute
}

func newViewRig(t *testing.T) *viewRig {
	t.Helper()

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	r := &viewRig{now: &now}

	var epoch int64
	r.a, epoch = newBrowserAllocator(t, func() time.Time { return *r.now })

	g := publishedBrowserGolden(t, r.a, epoch)
	r.app = newApp(t, r.a)

	key, err := r.a.CreateApplicationKey(t.Context(), keyFor(r.app, "lv", "browser:live-view"))
	if err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	r.key = key
	r.session, r.compute = startedSession(t, r.a, r.app, g)

	return r
}

// mint mints a token of hash for the rig's session.
func (r *viewRig) mint(t *testing.T, hash string, mode browser.ViewMode) (browser.LiveView, error) {
	t.Helper()

	return r.a.MintBrowserLiveView(t.Context(), NewBrowserLiveView{SessionID: r.session.ID,
		ApplicationID: r.app.ID, KeyID: r.key.ID, Mode: mode, Hash: hash, TTL: browser.DefaultViewTTL})
}

// A TOKEN IS MINTED FOR ONE SESSION OF ITS APPLICATION AND OPENS VIEWS UNTIL IT EXPIRES:
// it is read back by its hash alone, and another application's session is none.
func TestALiveViewIsMintedForOneSessionOfItsApplication(t *testing.T) {
	r := newViewRig(t)

	v, err := r.mint(t, hashOf("view-1"), browser.ViewInput)
	if err != nil {
		t.Fatalf("MintBrowserLiveView: %v", err)
	}

	got, err := r.a.BrowserLiveViewByHash(t.Context(), hashOf("view-1"))
	if err != nil {
		t.Fatalf("BrowserLiveViewByHash: %v", err)
	}

	if got.ID != v.ID || got.SessionID != r.session.ID || got.KeyID != r.key.ID || got.Mode != browser.ViewInput ||
		!got.OpensAt(*r.now) || got.OpensAt(r.now.Add(browser.DefaultViewTTL)) {
		t.Errorf("the token reads %+v", got)
	}

	other := newApp2(t, r.a)

	otherKey, err := r.a.CreateApplicationKey(t.Context(), keyFor(other, "other", "browser:live-view"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = r.a.MintBrowserLiveView(t.Context(), NewBrowserLiveView{SessionID: r.session.ID,
		ApplicationID: other.ID, KeyID: otherKey.ID, Mode: browser.ViewWatch, Hash: hashOf("view-2"),
		TTL: browser.DefaultViewTTL})
	if !errors.Is(err, ErrBrowserSessionNotFound) {
		t.Errorf("a token of another application's session = %v, want ErrBrowserSessionNotFound", err)
	}

	for name, n := range map[string]NewBrowserLiveView{
		"a mode billet does not know": {Mode: "drive", TTL: browser.DefaultViewTTL},
		"too short":                   {Mode: browser.ViewWatch, TTL: browser.MinViewTTL - time.Second},
		"too long":                    {Mode: browser.ViewWatch, TTL: browser.MaxViewTTL + time.Second},
	} {
		n.SessionID, n.ApplicationID, n.KeyID, n.Hash = r.session.ID, r.app.ID, r.key.ID, hashOf("view-"+name)

		if _, err := r.a.MintBrowserLiveView(t.Context(), n); !errors.Is(err, ErrBrowserRefused) {
			t.Errorf("%s: = %v, want ErrBrowserRefused", name, err)
		}
	}
}

// newApp2 registers a second application.
func newApp2(t *testing.T, a *Allocator) Application {
	t.Helper()

	app, err := a.CreateApplication(t.Context(), NewApplication{Name: "frontend",
		Owner:  ApplicationOwner{ID: 4242, Login: "acme", Type: "Organization"},
		Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	return app
}

// A REVOKED KEY MINTS NOTHING, and an application whose key it is not is none.
func TestALiveViewIsMintedOnlyByAKeyThatStands(t *testing.T) {
	r := newViewRig(t)

	if _, err := r.a.RevokeApplicationKey(t.Context(), r.key.ID, ApplicationKeyRevoked, "operator ops"); err != nil {
		t.Fatalf("RevokeApplicationKey: %v", err)
	}

	if _, err := r.mint(t, hashOf("view-1"), browser.ViewWatch); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("a token minted by a revoked key = %v, want ErrApplicationNotFound", err)
	}

	// A REVOKED KEY LEARNS NOTHING OF A SESSION: one that does not exist answers as one
	// that does.
	if _, err := r.a.MintBrowserLiveView(t.Context(), NewBrowserLiveView{SessionID: r.app.ID,
		ApplicationID: r.app.ID, KeyID: r.key.ID, Mode: browser.ViewWatch, Hash: hashOf("view-2"),
		TTL: browser.DefaultViewTTL}); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("a revoked key's token for a session that does not exist = %v, want ErrApplicationNotFound", err)
	}
}

// A SESSION THAT HAS BEGUN TO END OPENS NO NEW VIEW, and its end forgets its tokens.
func TestASessionEndingMintsNoViewAndItsEndForgetsThem(t *testing.T) {
	r := newViewRig(t)

	if _, err := r.mint(t, hashOf("view-1"), browser.ViewWatch); err != nil {
		t.Fatalf("MintBrowserLiveView: %v", err)
	}

	if err := r.a.RequestBrowserRelease(t.Context(), r.session.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	if _, err := r.mint(t, hashOf("view-2"), browser.ViewWatch); !errors.Is(err, ErrBrowserSessionEnding) {
		t.Errorf("a token of a session asked to release = %v, want ErrBrowserSessionEnding", err)
	}

	if err := r.a.MarkComputeGone(t.Context(), r.compute.ID, r.compute.Epoch, workspace.ProofTeardownStopped,
		""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if _, err := r.a.BrowserLiveViewByHash(t.Context(), hashOf("view-1")); !errors.Is(err,
		ErrBrowserLiveViewNotFound) {
		t.Errorf("a token of a session that ended reads %v, want ErrBrowserLiveViewNotFound", err)
	}
}

// A SESSION ASKED TO RELEASE WHILE IT STILL STARTS OPENS NO NEW VIEW EITHER: its state
// is starting until its start is proved, and its request is what says it is ending.
func TestASessionStillStartingAskedToReleaseMintsNoView(t *testing.T) {
	r := newViewRig(t)

	s, _, err := r.a.CreateBrowserSession(t.Context(), aSessionRequest(r.app, goldenOf(t, r.a, r.session.GoldenID)))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	if err := r.a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	if got := sessionOf(t, r.a, s.ID); got.State != browser.StateStarting {
		t.Fatalf("the session reads %s, want still starting", got.State)
	}

	_, err = r.a.MintBrowserLiveView(t.Context(), NewBrowserLiveView{SessionID: s.ID, ApplicationID: r.app.ID,
		KeyID: r.key.ID, Mode: browser.ViewWatch, Hash: hashOf("view-starting"), TTL: browser.DefaultViewTTL})
	if !errors.Is(err, ErrBrowserSessionEnding) {
		t.Errorf("a token of a starting session asked to release = %v, want ErrBrowserSessionEnding", err)
	}
}

// A SESSION HOLDS AT MOST browser.MaxStandingViews TOKENS THAT MAY OPEN A VIEW: one
// revoked or expired is not counted, and an ended one is forgotten an hour on.
func TestASessionHoldsBoundedLiveViews(t *testing.T) {
	r := newViewRig(t)

	var first browser.LiveView

	for i := range browser.MaxStandingViews {
		v, err := r.mint(t, hashOf("view-"+string(rune('a'+i))), browser.ViewWatch)
		if err != nil {
			t.Fatalf("mint %d: %v", i, err)
		}

		if i == 0 {
			first = v
		}
	}

	if _, err := r.mint(t, hashOf("view-over"), browser.ViewWatch); !errors.Is(err, ErrTooManyBrowserLiveViews) {
		t.Fatalf("a token past the bound = %v, want ErrTooManyBrowserLiveViews", err)
	}

	if _, err := r.a.RevokeBrowserLiveView(t.Context(), first.ID, r.app.ID, r.key.ID, "application"); err != nil {
		t.Fatalf("RevokeBrowserLiveView: %v", err)
	}

	if _, err := r.mint(t, hashOf("view-after-revoke"), browser.ViewWatch); err != nil {
		t.Errorf("a token after one was revoked = %v, want it minted", err)
	}

	// EVERY ONE EXPIRED, AND STILL KEPT: none counts, though none is forgotten yet.
	*r.now = r.now.Add(browser.DefaultViewTTL + time.Minute)

	for i := range browser.MaxStandingViews {
		if _, err := r.mint(t, hashOf("view-expired-"+string(rune('a'+i))), browser.ViewWatch); err != nil {
			t.Fatalf("a token while the others expired but are kept, %d: %v", i, err)
		}
	}

	// AN HOUR AND MORE AFTER, the mint forgets the revoked one, and keeps every one that
	// only expired: a view it opened may still be open, and only its revocation ends it.
	*r.now = r.now.Add(browser.DefaultViewTTL + liveViewsKept + time.Minute)

	if _, err := r.mint(t, hashOf("view-later"), browser.ViewWatch); err != nil {
		t.Fatalf("a token after the others expired = %v, want it minted", err)
	}

	if _, err := r.a.BrowserLiveView(t.Context(), first.ID); !errors.Is(err, ErrBrowserLiveViewNotFound) {
		t.Errorf("a token revoked over an hour ago reads %v, want it forgotten", err)
	}

	expired, err := r.a.BrowserLiveViewByHash(t.Context(), hashOf("view-b"))
	if err != nil {
		t.Fatalf("a token that only expired was forgotten: %v", err)
	}

	if _, err := r.a.RevokeBrowserLiveView(t.Context(), expired.ID, r.app.ID, r.key.ID, "application"); err != nil {
		t.Errorf("a token that only expired could not be revoked: %v", err)
	}
}

// A TOKEN IS REVOKED BY ITS APPLICATION, ONCE, and the edge's watch reads the
// revocation; another application's is none.
func TestALiveViewIsRevokedOnceByItsApplication(t *testing.T) {
	r := newViewRig(t)

	v, err := r.mint(t, hashOf("view-1"), browser.ViewWatch)
	if err != nil {
		t.Fatalf("MintBrowserLiveView: %v", err)
	}

	other := newApp2(t, r.a)

	otherKey, err := r.a.CreateApplicationKey(t.Context(), keyFor(other, "other", "browser:live-view"))
	if err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	if _, err := r.a.RevokeBrowserLiveView(t.Context(), v.ID, other.ID, otherKey.ID, "application"); !errors.Is(err,
		ErrBrowserLiveViewNotFound) {
		t.Errorf("another application's revoke = %v, want ErrBrowserLiveViewNotFound", err)
	}

	since := *r.now

	if _, err := r.a.RevokeBrowserLiveView(t.Context(), v.ID, r.app.ID, r.key.ID, "application"); err != nil {
		t.Fatalf("RevokeBrowserLiveView: %v", err)
	}

	*r.now = r.now.Add(time.Minute)

	// A SECOND REVOKE ANSWERS THE FIRST, its time and its actor.
	got, err := r.a.RevokeBrowserLiveView(t.Context(), v.ID, r.app.ID, r.key.ID, "operator ops")
	if err != nil || got.OpensAt(*r.now) || got.RevokedBy != "application" || !got.RevokedAt.Equal(since) {
		t.Errorf("a revoked token reads %+v (%v), want revoked once, by the application", got, err)
	}

	ended, err := r.a.BrowserLiveViewsRevokedSince(t.Context(), since.Add(-time.Second), "", 10)
	if err != nil || len(ended) != 1 || ended[0].ID != v.ID {
		t.Errorf("the revoked since are %+v (%v)", ended, err)
	}
}

// A KEY REVOKED MINTS NOTHING AND ITS TOKENS DO NOT FILL THE SESSION: another key of the
// application mints in their place, and the revoked key revokes nothing either.
func TestARevokedKeysTokensDoNotFillTheSession(t *testing.T) {
	r := newViewRig(t)

	for i := range browser.MaxStandingViews {
		if _, err := r.mint(t, hashOf("view-"+string(rune('a'+i))), browser.ViewWatch); err != nil {
			t.Fatalf("mint %d: %v", i, err)
		}
	}

	if _, err := r.a.RevokeApplicationKey(t.Context(), r.key.ID, ApplicationKeyRevoked, "operator ops"); err != nil {
		t.Fatalf("RevokeApplicationKey: %v", err)
	}

	next, err := r.a.CreateApplicationKey(t.Context(), keyFor(r.app, "next", "browser:live-view"))
	if err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	if _, err := r.a.MintBrowserLiveView(t.Context(), NewBrowserLiveView{SessionID: r.session.ID,
		ApplicationID: r.app.ID, KeyID: next.ID, Mode: browser.ViewWatch, Hash: hashOf("view-next"),
		TTL: browser.DefaultViewTTL}); err != nil {
		t.Errorf("the next key's token = %v, want it minted", err)
	}

	first, err := r.a.BrowserLiveViewByHash(t.Context(), hashOf("view-a"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := r.a.RevokeBrowserLiveView(t.Context(), first.ID, r.app.ID, r.key.ID, "application"); !errors.Is(err,
		ErrApplicationNotFound) {
		t.Errorf("a revoke by a revoked key = %v, want ErrApplicationNotFound", err)
	}
}

// A KEY THAT IS NOT THE APPLICATION'S, OR THAT EXPIRES NOW, MINTS NOTHING.
func TestALiveViewIsMintedOnlyByTheApplicationsKeyInTime(t *testing.T) {
	r := newViewRig(t)

	other := newApp2(t, r.a)

	foreign, err := r.a.CreateApplicationKey(t.Context(), keyFor(other, "foreign", "browser:live-view"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := r.a.MintBrowserLiveView(t.Context(), NewBrowserLiveView{SessionID: r.session.ID,
		ApplicationID: r.app.ID, KeyID: foreign.ID, Mode: browser.ViewWatch, Hash: hashOf("view-foreign"),
		TTL: browser.DefaultViewTTL}); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("a token minted by another application's key = %v, want ErrApplicationNotFound", err)
	}

	n := keyFor(r.app, "brief", "browser:live-view")
	n.ExpiresAt = r.now.Add(time.Minute)

	brief, err := r.a.CreateApplicationKey(t.Context(), n)
	if err != nil {
		t.Fatal(err)
	}

	*r.now = n.ExpiresAt

	if _, err := r.a.MintBrowserLiveView(t.Context(), NewBrowserLiveView{SessionID: r.session.ID,
		ApplicationID: r.app.ID, KeyID: brief.ID, Mode: browser.ViewWatch, Hash: hashOf("view-brief"),
		TTL: browser.DefaultViewTTL}); !errors.Is(err, ErrApplicationNotFound) {
		t.Errorf("a token minted by a key expiring now = %v, want ErrApplicationNotFound", err)
	}
}

// A FRESH REVOCATION OUTLIVES ITS TOKEN'S EXPIRY: the edge's watch still reads it, until
// an hour after the revocation itself.
func TestAFreshRevocationIsKeptForTheWatch(t *testing.T) {
	r := newViewRig(t)

	v, err := r.mint(t, hashOf("view-1"), browser.ViewWatch)
	if err != nil {
		t.Fatal(err)
	}

	// REVOKED LONG AFTER IT EXPIRED.
	*r.now = r.now.Add(browser.DefaultViewTTL + liveViewsKept + time.Minute)
	revoked := *r.now

	if _, err := r.a.RevokeBrowserLiveView(t.Context(), v.ID, r.app.ID, r.key.ID, "application"); err != nil {
		t.Fatal(err)
	}

	if _, err := r.mint(t, hashOf("view-2"), browser.ViewWatch); err != nil {
		t.Fatal(err)
	}

	ended, err := r.a.BrowserLiveViewsRevokedSince(t.Context(), revoked.Add(-time.Second), "", 10)
	if err != nil || len(ended) != 1 || ended[0].ID != v.ID {
		t.Errorf("a fresh revocation of an old token reads %+v (%v), want it kept for the watch", ended, err)
	}
}

// A SESSION HOLDS AT MOST browser.MaxSessionViews TOKENS IN ALL: revoked ones count until
// they are forgotten.
func TestASessionsTokensAreBoundedInAll(t *testing.T) {
	r := newViewRig(t)

	for i := range browser.MaxSessionViews {
		v, err := r.mint(t, hashOf("view-"+strconv.Itoa(i)), browser.ViewWatch)
		if err != nil {
			t.Fatalf("mint %d: %v", i, err)
		}

		if _, err := r.a.RevokeBrowserLiveView(t.Context(), v.ID, r.app.ID, r.key.ID, "application"); err != nil {
			t.Fatalf("revoke %d: %v", i, err)
		}
	}

	if _, err := r.mint(t, hashOf("view-over"), browser.ViewWatch); !errors.Is(err, ErrBrowserLiveViewsHeld) {
		t.Errorf("a token past every one the session may hold = %v, want ErrBrowserLiveViewsHeld", err)
	}
}

// THE EDGE READS THE TOKENS OF THE VIEWS OPEN IN ONE BATCH: each as it reads one, a
// revoked one with its revocation, and an id that names none left out.
func TestBrowserLiveViewsAreReadInABatch(t *testing.T) {
	r := newViewRig(t)

	first, err := r.mint(t, hashOf("view-1"), browser.ViewWatch)
	if err != nil {
		t.Fatal(err)
	}

	second, err := r.mint(t, hashOf("view-2"), browser.ViewInput)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := r.a.RevokeBrowserLiveView(t.Context(), second.ID, r.app.ID, r.key.ID, "application"); err != nil {
		t.Fatal(err)
	}

	// ONE ID, the one-row read; and one that names none, nothing.
	one, err := r.a.BrowserLiveViewsByID(t.Context(), []string{second.ID})
	if err != nil || len(one) != 1 || one[0].RevokedAt.IsZero() {
		t.Errorf("the one-row read %+v (%v)", one, err)
	}

	if none, err := r.a.BrowserLiveViewsByID(t.Context(), []string{r.app.ID}); err != nil || len(none) != 0 {
		t.Errorf("the one-row read of an id that names no token = %+v (%v)", none, err)
	}

	got, err := r.a.BrowserLiveViewsByID(t.Context(), []string{first.ID, second.ID, r.app.ID, "not-an-id"})
	if err != nil {
		t.Fatalf("BrowserLiveViewsByID: %v", err)
	}

	byID := map[string]browser.LiveView{}
	for _, v := range got {
		byID[v.ID] = v
	}

	if len(got) != 2 || byID[first.ID].Mode != browser.ViewWatch || !byID[first.ID].RevokedAt.IsZero() ||
		byID[second.ID].RevokedAt.IsZero() || byID[second.ID].Mode != browser.ViewInput {
		t.Errorf("the batch read %+v", got)
	}
}

// A VIEW'S ADMISSION READS ITS TOKEN, ITS SESSION AND ITS KEY TOGETHER: each as it stands,
// and none when any of the three is gone.
func TestAViewsAdmissionReadsItAllTogether(t *testing.T) {
	r := newViewRig(t)

	v, err := r.mint(t, hashOf("view-1"), browser.ViewInput)
	if err != nil {
		t.Fatal(err)
	}

	got, err := r.a.BrowserViewAdmission(t.Context(), v.ID)
	if err != nil {
		t.Fatalf("BrowserViewAdmission: %v", err)
	}

	if got.View.ID != v.ID || got.View.Mode != browser.ViewInput || got.Session.ID != r.session.ID ||
		got.Session.State != browser.StateRunning || got.Session.ComputeID != r.compute.ID ||
		got.Session.ApplicationID != r.app.ID || got.Key.ID != r.key.ID || got.Key.ApplicationID != r.app.ID ||
		!got.Key.StandsAt(*r.now) {
		t.Errorf("the admission read %+v", got)
	}

	// THE SESSION'S RELEASE ASKED, AND THE KEY REVOKED, are seen in the same read.
	if err := r.a.RequestBrowserRelease(t.Context(), r.session.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatal(err)
	}

	if _, err := r.a.RevokeApplicationKey(t.Context(), r.key.ID, ApplicationKeyRevoked, "operator ops"); err != nil {
		t.Fatal(err)
	}

	got, err = r.a.BrowserViewAdmission(t.Context(), v.ID)
	if err != nil || got.Session.Request != browser.RequestRelease || got.Key.StandsAt(*r.now) {
		t.Errorf("after a release and a revocation the admission read %+v (%v)", got, err)
	}

	if _, err := r.a.BrowserViewAdmission(t.Context(), r.app.ID); !errors.Is(err, ErrBrowserLiveViewNotFound) {
		t.Errorf("the admission of a token that does not exist = %v", err)
	}
}

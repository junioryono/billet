package alloc

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/appevent"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// keepAliveClock is a clock a keep-alive test moves.
type keepAliveClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *keepAliveClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *keepAliveClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(d)
}

// newKeepAliveAllocator is a ledger with one Firecracker host at the probe's wire, room for
// four sessions of the test's browser golden, on clock.
func newKeepAliveAllocator(t *testing.T, clock *keepAliveClock) (*Allocator, int64) {
	t.Helper()

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
		[]config.Tier{tier("small", 2, 4*config.GiB)}, WithClock(clock.Now))

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = KeepAliveWireVersion, KeepAliveWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces, reg.RunsBrowsers = true, true

	epoch, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return a, epoch
}

// keepAliveFixture is a ledger, a published browser golden, an application and its
// key-encryption key.
type keepAliveFixture struct {
	a     *Allocator
	clock *keepAliveClock
	g     workspace.Golden
	app   Application
	ring  func(contextID string) DataKey
}

func newKeepAliveFixture(t *testing.T) keepAliveFixture {
	t.Helper()

	clock := &keepAliveClock{now: time.Now().UTC().Truncate(time.Second)}
	a, epoch := newKeepAliveAllocator(t, clock)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)

	return keepAliveFixture{a: a, clock: clock, g: g, app: app, ring: func(contextID string) DataKey {
		return withDataKey(t, a, ring, keyID, contextID)
	}}
}

// readyContext is a context of the fixture's application with a READY version, its writer
// ended, as a session that saved it leaves it.
func (f keepAliveFixture) readyContext(t *testing.T, external string) browser.Context {
	t.Helper()

	c := newContext(t, f.a, f.app, external)

	return f.newVersion(t, c.ID)
}

// newVersion saves a new READY version of context id, as a persisting session does.
func (f keepAliveFixture) newVersion(t *testing.T, id string) browser.Context {
	t.Helper()

	dk := f.ring(id)
	s := runningContextSession(t, f.a, contextSessionRequest(t, f.a, f.app, f.g, id, true))

	// SAVED AS savedVersion SAVES, its bound on this test's clock.
	if err := f.a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	versionID, err := newLeaseID()
	if err != nil {
		t.Fatal(err)
	}

	v, err := f.a.BeginContextSave(t.Context(), ContextSave{SessionID: s.ID, VersionID: versionID,
		ObjectKey: "objects/" + versionID, Store: testStore, DataKeyID: dk.ID, SaveBy: f.clock.Now().Add(10 * time.Minute)})
	if err != nil {
		t.Fatalf("BeginContextSave: %v", err)
	}

	if err := f.a.RecordContextSaved(t.Context(), v.ID, 4096, aDigest); err != nil {
		t.Fatalf("RecordContextSaved: %v", err)
	}

	if err := f.a.MarkContextVersionReady(t.Context(), v.ID, 8192, dk.ID); err != nil {
		t.Fatalf("MarkContextVersionReady: %v", err)
	}

	endedSession(t, f.a, s)

	return contextOf(t, f.a, id).Context
}

// set keeps c alive, its first slot now.
func (f keepAliveFixture) set(t *testing.T, c browser.Context) browser.KeepAlive {
	t.Helper()

	k, err := f.a.SetKeepAlive(t.Context(), KeepAliveSet{ApplicationID: f.app.ID, ContextID: c.ID, Every: 6 * time.Hour,
		Probe:  browser.KeepAliveProbe{URL: "https://example.com/account", SignedIn: "#account", SignedOut: "form#login"},
		NextAt: f.clock.Now(), By: "application"})
	if err != nil {
		t.Fatalf("SetKeepAlive: %v", err)
	}

	return k
}

// fireOf is the firing of k's slot as the controller asks it: a persisting session of its
// context on its golden, with no key.
func (f keepAliveFixture) fireOf(t *testing.T, k browser.KeepAlive, window time.Duration, limit int) KeepAliveFire {
	t.Helper()

	req := contextSessionRequest(t, f.a, f.app, f.g, k.ContextID, true)
	req.KeyID = ""

	return KeepAliveFire{ContextID: k.ContextID, Epoch: k.Epoch, Slot: k.NextAt, Session: req, Window: window,
		Cap: limit, Next: k.NextAt.Add(k.Every)}
}

func keepAliveOf(t *testing.T, f keepAliveFixture, contextID string) browser.KeepAlive {
	t.Helper()

	k, _, err := f.a.KeepAliveOf(t.Context(), f.app.ID, contextID)
	if err != nil {
		t.Fatalf("KeepAliveOf: %v", err)
	}

	return k
}

// A KEEP-ALIVE'S SLOT FIRES ONCE (#1032): its firing starts a persisting session of its
// context with no key, recorded as the run's, and moves the schedule to its next slot in
// the same transaction, so the same slot fired again, by this pass or another controller's,
// is refused; the session is placed only where the probe can be asked.
func TestAKeepAlivesSlotFiresOnce(t *testing.T) {
	f := newKeepAliveFixture(t)
	c := f.readyContext(t, "user-1")
	k := f.set(t, c)

	fire := f.fireOf(t, k, time.Hour, 10)

	s, run, err := f.a.FireKeepAlive(t.Context(), fire)
	if err != nil {
		t.Fatalf("FireKeepAlive: %v", err)
	}

	if !s.Persist || s.ContextID != c.ID || s.KeyID != "" || s.KeepAliveRun != run.ID || run.SessionID != s.ID ||
		!run.Slot.Equal(k.NextAt) {
		t.Fatalf("the firing started %+v for run %+v", s, run)
	}

	if got := keepAliveOf(t, f, c.ID); !got.NextAt.Equal(fire.Next) || got.Epoch == k.Epoch {
		t.Fatalf("after its firing the keep-alive is at %s (epoch %d), want %s and a new epoch", got.NextAt, got.Epoch,
			fire.Next)
	}

	if _, _, err := f.a.FireKeepAlive(t.Context(), fire); !errors.Is(err, ErrKeepAliveMoved) {
		t.Errorf("the same slot fired again = %v, want ErrKeepAliveMoved", err)
	}

	// ITS SESSION IS BILLET'S: no key of its application mints a live view of it, the
	// contexts' scope included.
	key, err := f.a.CreateApplicationKey(t.Context(), keyFor(f.app, "lv", "browser:contexts", "browser:live-view"))
	if err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	if _, err := f.a.MintBrowserLiveView(t.Context(), NewBrowserLiveView{SessionID: s.ID, ApplicationID: f.app.ID,
		KeyID: key.ID, Mode: browser.ViewWatch, Hash: hashOf("keep-alive-view"), TTL: browser.DefaultViewTTL,
		Contexts: true}); !errors.Is(err, ErrBrowserKeepAliveSession) {
		t.Errorf("a live view of a keep-alive's session = %v, want ErrBrowserKeepAliveSession", err)
	}

	// THE PROBE'S WIRE: a host below it is placed no keep-alive session.
	below := newKeepAliveFixtureAt(t, KeepAliveWireVersion-1)
	bc := below.readyContext(t, "user-1")

	if _, _, err := below.a.FireKeepAlive(t.Context(), below.fireOf(t, below.set(t, bc), time.Hour, 10)); !errors.Is(err,
		ErrNoCapacity) {
		t.Errorf("a keep-alive on a host below the probe's wire = %v, want ErrNoCapacity", err)
	}
}

// newKeepAliveFixtureAt is newKeepAliveFixture with its host registered at wire.
func newKeepAliveFixtureAt(t *testing.T, wire int) keepAliveFixture {
	t.Helper()

	clock := &keepAliveClock{now: time.Now().UTC().Truncate(time.Second)}

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
		[]config.Tier{tier("small", 2, 4*config.GiB)}, WithClock(clock.Now))

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = wire, wire
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces, reg.RunsBrowsers = true, true

	epoch, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)

	return keepAliveFixture{a: a, clock: clock, g: g, app: app, ring: func(contextID string) DataKey {
		return withDataKey(t, a, ring, keyID, contextID)
	}}
}

// THE WINDOW'S CAP IS NEVER PASSED: keep-alives fired at once, more of them due than the
// window allows, start exactly the cap's sessions, the rest refused as the window full and
// left due, because the count and the session are one transaction.
func TestConcurrentKeepAlivesNeverExceedTheWindowsCap(t *testing.T) {
	f := newKeepAliveFixture(t)

	const contexts, limit = 4, 2

	fires := make([]KeepAliveFire, 0, contexts)

	for i := range contexts {
		c := f.readyContext(t, "user-"+string(rune('a'+i)))
		fires = append(fires, f.fireOf(t, f.set(t, c), time.Hour, limit))
	}

	var (
		started, full atomic.Int32
		wg            sync.WaitGroup
	)

	for _, fire := range fires {
		wg.Go(func() {
			_, _, err := f.a.FireKeepAlive(t.Context(), fire)

			switch {
			case err == nil:
				started.Add(1)
			case errors.Is(err, ErrKeepAliveWindowFull):
				full.Add(1)
			default:
				t.Errorf("FireKeepAlive: %v", err)
			}
		})
	}

	wg.Wait()

	if started.Load() != limit || full.Load() != contexts-limit {
		t.Fatalf("%d keep-alives started and %d were refused for a full window, want %d and %d", started.Load(),
			full.Load(), limit, contexts-limit)
	}

	// A FULL WINDOW LEAVES ITS SLOT DUE, and the window's end admits it.
	due, err := f.a.DueKeepAlives(t.Context(), f.clock.Now(), 10)
	if err != nil || len(due) != contexts-limit {
		t.Fatalf("after the window filled %d keep-alives are due (%v), want %d", len(due), err, contexts-limit)
	}

	f.clock.advance(time.Hour + time.Second)

	if _, _, err := f.a.FireKeepAlive(t.Context(), f.fireOf(t, due[0], time.Hour, limit)); err != nil {
		t.Errorf("a slot the window held, once the window passed = %v", err)
	}
}

// CONTEXT.NEEDS_SIGN_IN IS RAISED ONCE FOR EACH SIGN-OUT: by the probe that moved the
// keep-alive into it, never by another that finds it still signed out, and again only once
// a proved sign-in has cleared it; an unknown never raises it.
func TestNeedsSignInIsRaisedOncePerSignOut(t *testing.T) {
	f := newKeepAliveFixture(t)
	c := f.readyContext(t, "user-1")

	runOf := func(t *testing.T) string {
		t.Helper()

		k := keepAliveOf(t, f, c.ID)
		if !k.NextAt.After(f.clock.Now()) {
			f.clock.advance(time.Second)
		} else {
			f.clock.advance(k.NextAt.Sub(f.clock.Now()))
		}

		k = keepAliveOf(t, f, c.ID)

		s, run, err := f.a.FireKeepAlive(t.Context(), f.fireOf(t, k, time.Minute, 100))
		if err != nil {
			t.Fatalf("FireKeepAlive: %v", err)
		}

		launchedAndRunning(t, f.a, s.ComputeID, computeEpoch(t, f.a, s.ComputeID))

		return run.ID
	}

	record := func(t *testing.T, run string, answer browser.SignIn, reason browser.RunReason) bool {
		t.Helper()

		raised, err := f.a.RecordKeepAliveProbe(t.Context(), run, answer, reason)
		if err != nil {
			t.Fatalf("RecordKeepAliveProbe(%s): %v", answer, err)
		}

		// ITS SESSION ENDS, as its release does, so the next slot has no writer before it.
		r, err := f.a.KeepAliveRun(t.Context(), run)
		if err != nil {
			t.Fatalf("KeepAliveRun: %v", err)
		}

		if s := sessionOf(t, f.a, r.SessionID); s.Open() {
			endedSession(t, f.a, s)
		}

		return raised
	}

	f.set(t, c)

	if record(t, runOf(t), browser.SignInUnknown, browser.RunNeither) {
		t.Error("an unknown raised context.needs_sign_in")
	}

	first := runOf(t)
	if !record(t, first, browser.SignInSignedOut, "") {
		t.Fatal("the first sign-out did not raise context.needs_sign_in")
	}

	// ANSWERED ONCE: the same run's answer recorded again changes nothing.
	if record(t, first, browser.SignInSignedOut, "") {
		t.Error("a run's sign-out recorded again raised context.needs_sign_in again")
	}

	k := keepAliveOf(t, f, c.ID)
	if k.SignIn != browser.SignInSignedOut || k.NeedsSignInAt.IsZero() || k.SignOutVersion != c.ReadyVersion {
		t.Fatalf("after a sign-out the keep-alive is %+v", k)
	}

	// SIGNED OUT ON THIS VERSION, a slot waits for a newer one.
	f.clock.advance(k.NextAt.Sub(f.clock.Now()))

	var skip *KeepAliveSkip
	if _, _, err := f.a.FireKeepAlive(t.Context(), f.fireOf(t, keepAliveOf(t, f, c.ID), time.Minute, 100)); !errors.As(
		err, &skip) || skip.Reason != browser.RunSignedOutWait {
		t.Fatalf("a slot of a context signed out on its READY version = %v, want skipped awaiting a sign-in", err)
	}

	// THE END USER SIGNS IN AGAIN through an application's session: a newer READY version.
	f.newVersion(t, c.ID)

	// SIGNED OUT AGAIN ON THE NEWER VERSION: its sign-in ended too, which is a sign-out of
	// its own, told again though no probe proved a sign-in between.
	if !record(t, runOf(t), browser.SignInSignedOut, "") {
		t.Error("a sign-out of a newer version was not told")
	}

	// SIGNED OUT AGAIN, ON THE NEW VERSION: the next slot waits for another.
	f.newVersion(t, c.ID)

	if record(t, runOf(t), browser.SignInSignedIn, "") {
		t.Error("a sign-in raised context.needs_sign_in")
	}

	if k := keepAliveOf(t, f, c.ID); k.SignIn != browser.SignInSignedIn || !k.NeedsSignInAt.IsZero() {
		t.Fatalf("after a sign-in the keep-alive is %+v", k)
	}

	if !record(t, runOf(t), browser.SignInSignedOut, "") {
		t.Error("a sign-out after a proved sign-in did not raise context.needs_sign_in")
	}

	// THE APPLICATION'S LOG SAYS IT THREE TIMES, once a sign-out of a version, each naming
	// the context by both its ids and when it was probed, and nothing of the page.
	var told []told

	for _, e := range eventsOf(t, f.a, c.ApplicationID) {
		if e.Type == appevent.ContextNeedsSignIn {
			told = append(told, e)
		}
	}

	if len(told) != 3 {
		t.Fatalf("the log told context.needs_sign_in %d times, want 3", len(told))
	}

	for _, e := range told {
		if e.Data["context_id"] != c.ID || e.Data["external_id"] != c.ExternalID || e.Data["probed_at"] == "" ||
			len(e.Data) != 3 {
			t.Errorf("context.needs_sign_in says %v, want its context %s (%s) and when it was probed", e.Data, c.ID,
				c.ExternalID)
		}
	}
}

// computeEpoch is a workspace compute's epoch.
func computeEpoch(t *testing.T, a *Allocator, id string) int64 {
	t.Helper()

	c, err := a.WorkspaceCompute(t.Context(), id)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	return c.Epoch
}

// AN UNKNOWN BACKS OFF, AND ONE NO ASKING AGAIN CHANGES PAUSES: a transient unknown pulls the
// next slot in by the back-off, never past the interval; an engine too old pauses the
// schedule, which nothing then fires, until its application sets it again.
func TestAnUnknownBacksOffOrPauses(t *testing.T) {
	f := newKeepAliveFixture(t)
	c := f.readyContext(t, "user-1")
	k := f.set(t, c)

	_, run, err := f.a.FireKeepAlive(t.Context(), f.fireOf(t, k, time.Minute, 100))
	if err != nil {
		t.Fatalf("FireKeepAlive: %v", err)
	}

	if _, err := f.a.RecordKeepAliveProbe(t.Context(), run.ID, browser.SignInUnknown, browser.RunNotLoaded); err != nil {
		t.Fatalf("RecordKeepAliveProbe: %v", err)
	}

	endedSession(t, f.a, sessionOf(t, f.a, run.SessionID))

	got := keepAliveOf(t, f, c.ID)
	if got.Attempts != 1 || !got.NextAt.Equal(f.clock.Now().Add(10*time.Minute)) || got.Paused != "" {
		t.Fatalf("after one unknown the keep-alive is at %s with %d attempts (paused %q), want %s, 1",
			got.NextAt, got.Attempts, got.Paused, f.clock.Now().Add(10*time.Minute))
	}

	f.clock.advance(10 * time.Minute)

	_, run, err = f.a.FireKeepAlive(t.Context(), f.fireOf(t, got, time.Minute, 100))
	if err != nil {
		t.Fatalf("FireKeepAlive: %v", err)
	}

	if _, err := f.a.RecordKeepAliveProbe(t.Context(), run.ID, browser.SignInUnknown, browser.RunNotOffered); err != nil {
		t.Fatalf("RecordKeepAliveProbe: %v", err)
	}

	if got := keepAliveOf(t, f, c.ID); got.Paused != browser.RunNotOffered {
		t.Fatalf("an engine too old left the keep-alive %+v, want it paused", got)
	}

	f.clock.advance(7 * time.Hour)

	if due, err := f.a.DueKeepAlives(t.Context(), f.clock.Now(), 10); err != nil || len(due) != 0 {
		t.Fatalf("a paused keep-alive is due: %+v, %v", due, err)
	}

	// SET AGAIN, it runs again.
	f.set(t, c)

	if due, err := f.a.DueKeepAlives(t.Context(), f.clock.Now(), 10); err != nil || len(due) != 1 {
		t.Errorf("a keep-alive set again is not due: %+v, %v", due, err)
	}

	if browser.RetryAfter(0, time.Hour) != 10*time.Minute || browser.RetryAfter(2, time.Hour) != 40*time.Minute ||
		browser.RetryAfter(10, time.Hour) != time.Hour {
		t.Errorf("the back-off is %s, %s, %s; want 10m, 40m, 1h", browser.RetryAfter(0, time.Hour),
			browser.RetryAfter(2, time.Hour), browser.RetryAfter(10, time.Hour))
	}
}

// A RUN WHOSE SESSION ENDS BEFORE ITS PROBE ANSWERED IS UNKNOWN, NOT RUN, which backs off as
// any unknown, and never raises context.needs_sign_in.
func TestARunWhoseSessionEndedUnansweredIsUnknown(t *testing.T) {
	f := newKeepAliveFixture(t)
	c := f.readyContext(t, "user-1")

	s, run, err := f.a.FireKeepAlive(t.Context(), f.fireOf(t, f.set(t, c), time.Minute, 100))
	if err != nil {
		t.Fatalf("FireKeepAlive: %v", err)
	}

	launchedAndRunning(t, f.a, s.ComputeID, computeEpoch(t, f.a, s.ComputeID))

	if err := f.a.MarkBrowserStarted(t.Context(), s.ID, sessionOf(t, f.a, s.ID).Epoch, BrowserStarted{Launch: "l1",
		Product: chrome158, Identity: `{"locale":"en-US"}`}); err != nil {
		t.Fatalf("MarkBrowserStarted: %v", err)
	}

	endedSession(t, f.a, sessionOf(t, f.a, s.ID))

	got, err := f.a.KeepAliveRun(t.Context(), run.ID)
	if err != nil || got.Answer != browser.SignInUnknown || got.Reason != browser.RunNotRun || got.EndedAt.IsZero() {
		t.Fatalf("a run whose session ended unanswered is %+v (%v), want unknown, not run, ended", got, err)
	}

	// ITS COMPUTE ENDED, AND IT BEGAN NO SAVE: no save was lost, and none is told failed.
	if ended := sessionOf(t, f.a, s.ID); ended.SaveLost() || ended.Detail != KeepAliveUnprovedDetail || ended.Persist {
		t.Errorf("a keep-alive session ended before its probe reads %q (persist %t)", ended.Detail, ended.Persist)
	}

	for _, e := range eventsOf(t, f.a, f.app.ID) {
		if e.Type == appevent.ContextSaveFailed {
			t.Errorf("a keep-alive session that began no save was told failed: %v", e.Data)
		}
	}

	if k := keepAliveOf(t, f, c.ID); k.Attempts != 1 || !k.NeedsSignInAt.IsZero() {
		t.Errorf("after a run not run the keep-alive is %+v, want one attempt and no sign-in asked", k)
	}

	// AN ANSWER THAT ARRIVES AFTER ITS SESSION ENDED CHANGES NOTHING.
	if raised, err := f.a.RecordKeepAliveProbe(t.Context(), run.ID, browser.SignInSignedOut, ""); err != nil || raised {
		t.Errorf("a sign-out recorded after its run ended = %t, %v; want nothing", raised, err)
	}
}

// A SLOT WITH NOTHING TO KEEP IS SKIPPED, AND A CONTEXT'S DELETION ENDS ITS KEEP-ALIVE: a
// context with no READY version starts no session, its skip recorded as a run with none and
// its schedule moved on; once the context is deleted its keep-alive is gone.
func TestASlotWithNothingToKeepIsSkippedAndADeletionEndsTheKeepAlive(t *testing.T) {
	f := newKeepAliveFixture(t)
	c := newContext(t, f.a, f.app, "user-1")
	k := f.set(t, c)

	var skip *KeepAliveSkip
	if _, _, err := f.a.FireKeepAlive(t.Context(), f.fireOf(t, k, time.Minute, 100)); !errors.As(err, &skip) ||
		skip.Reason != browser.RunEmpty {
		t.Fatalf("a keep-alive of a context with no READY version = %v, want skipped as empty", err)
	}

	next := k.NextAt.Add(k.Every)
	if err := f.a.SkipKeepAliveSlot(t.Context(), c.ID, k.Epoch, k.NextAt, browser.RunEmpty, next); err != nil {
		t.Fatalf("SkipKeepAliveSlot: %v", err)
	}

	if err := f.a.SkipKeepAliveSlot(t.Context(), c.ID, k.Epoch, k.NextAt, browser.RunEmpty, next); !errors.Is(err,
		ErrKeepAliveMoved) {
		t.Errorf("the same slot skipped again = %v, want ErrKeepAliveMoved", err)
	}

	got, last, err := f.a.KeepAliveOf(t.Context(), f.app.ID, c.ID)
	if err != nil || !got.NextAt.Equal(next) || last == nil || last.SessionID != "" || last.Reason != browser.RunEmpty {
		t.Fatalf("after a skip the keep-alive is %+v with run %+v (%v)", got, last, err)
	}

	if _, err := f.a.DeleteBrowserContextOf(t.Context(), f.app.ID, c.ID, "application"); err != nil {
		t.Fatalf("DeleteBrowserContextOf: %v", err)
	}

	if _, _, err := f.a.KeepAliveOf(t.Context(), f.app.ID, c.ID); !errors.Is(err, ErrKeepAliveNotFound) {
		t.Errorf("a deleted context's keep-alive = %v, want ErrKeepAliveNotFound", err)
	}

	// ANOTHER APPLICATION'S CONTEXT HAS NO KEEP-ALIVE TO SET OR READ.
	other := newApp2(t, f.a)
	oc := newContext(t, f.a, f.app, "user-2")

	if _, err := f.a.SetKeepAlive(t.Context(), KeepAliveSet{ApplicationID: other.ID, ContextID: oc.ID, Every: time.Hour,
		Probe: browser.KeepAliveProbe{URL: "https://x/", SignedIn: "#a", SignedOut: "#b"}, NextAt: f.clock.Now(),
		By: "other"}); !errors.Is(err, ErrBrowserContextNotFound) {
		t.Errorf("another application's keep-alive = %v, want ErrBrowserContextNotFound", err)
	}

	if !strings.Contains((&KeepAliveSkip{Reason: browser.RunEmpty}).Error(), "empty") {
		t.Error("a skip does not say why")
	}
}

// A RUN OF SETTINGS SINCE REPLACED TELLS THE KEEP-ALIVE NOTHING: an application that set
// its keep-alive again is not paused by the old settings' invalid_selector, nor told a
// sign-out they found, and nor is one that cleared it and set it anew; each run keeps its
// own answer. Each case on a context of its own, so no answer is held back by another's.
func TestARunOfOlderSettingsChangesNothingOfTheNewer(t *testing.T) {
	f := newKeepAliveFixture(t)

	for _, tc := range []struct {
		name   string
		signIn browser.SignIn
		reason browser.RunReason
		clear  bool
	}{
		{"set again, then invalid_selector", browser.SignInUnknown, browser.RunInvalidSelector, false},
		{"set again, then signed_out", browser.SignInSignedOut, "", false},
		{"cleared and set anew, then invalid_selector", browser.SignInUnknown, browser.RunInvalidSelector, true},
		{"cleared and set anew, then signed_out", browser.SignInSignedOut, "", true},
	} {
		c := f.readyContext(t, "user-"+strings.ReplaceAll(tc.name, " ", "-"))
		k := f.set(t, c)

		_, run, err := f.a.FireKeepAlive(t.Context(), f.fireOf(t, k, time.Hour, 100))
		if err != nil {
			t.Fatalf("%s: FireKeepAlive: %v", tc.name, err)
		}

		if tc.clear {
			if err := f.a.ClearKeepAlive(t.Context(), f.app.ID, c.ID); err != nil {
				t.Fatalf("%s: ClearKeepAlive: %v", tc.name, err)
			}
		}

		// ANOTHER INTERVAL ALONE KEEPS THE SETTINGS: it says nothing of what a probe answers.
		every, err := f.a.SetKeepAlive(t.Context(), KeepAliveSet{ApplicationID: f.app.ID, ContextID: c.ID,
			Every: 7 * time.Hour, Probe: k.Probe, NextAt: f.clock.Now().Add(time.Hour), By: "application"})
		switch {
		case err != nil:
			t.Fatalf("%s: SetKeepAlive: %v", tc.name, err)
		case !tc.clear && every.Settings != k.Settings:
			t.Fatalf("%s: another interval replaced the settings %q with %q", tc.name, k.Settings, every.Settings)
		case tc.clear && every.Settings == k.Settings:
			// CLEARED AND SET ANEW draws new settings, the same probe or not.
			t.Fatalf("%s: a keep-alive cleared and set anew kept its settings %q", tc.name, every.Settings)
		}

		probe := k.Probe
		probe.SignedOut = "form#sign-in"

		set, err := f.a.SetKeepAlive(t.Context(), KeepAliveSet{ApplicationID: f.app.ID, ContextID: c.ID,
			Every: 7 * time.Hour, Probe: probe, NextAt: f.clock.Now().Add(time.Hour), By: "application"})
		if err != nil || set.Settings == k.Settings || set.Settings == "" {
			t.Fatalf("%s: another probe kept its settings %q (%v)", tc.name, set.Settings, err)
		}

		raised, err := f.a.RecordKeepAliveProbe(t.Context(), run.ID, tc.signIn, tc.reason)
		if err != nil || raised {
			t.Fatalf("%s: RecordKeepAliveProbe = %t, %v", tc.name, raised, err)
		}

		if got := keepAliveOf(t, f, c.ID); got.Paused != "" || got.Attempts != 0 || got.SignIn != "" ||
			!got.NeedsSignInAt.IsZero() {
			t.Errorf("%s: an older run's answer moved the keep-alive set since: %+v", tc.name, got)
		}

		if got, err := f.a.KeepAliveRun(t.Context(), run.ID); err != nil || got.Answer != tc.signIn ||
			got.Settings != k.Settings {
			t.Errorf("%s: the older run reads %+v, %v; want its own answer under its own settings", tc.name, got, err)
		}
	}

	for _, e := range eventsOf(t, f.a, f.app.ID) {
		if e.Type == appevent.ContextNeedsSignIn {
			t.Errorf("an older run's sign-out was told: %v", e.Data)
		}
	}
}

// A PROBE CHANGED FORGETS WHAT THE OLD ONE FOUND: a sign-out its old selectors found no
// longer holds its slots awaiting a sign-in, so the corrected probe runs on the version it
// was found on; a keep-alive set again with the same probe keeps it.
func TestAChangedProbeForgetsWhatTheOldOneFound(t *testing.T) {
	f := newKeepAliveFixture(t)
	c := f.readyContext(t, "user-1")
	k := f.set(t, c)

	s, run, err := f.a.FireKeepAlive(t.Context(), f.fireOf(t, k, time.Hour, 100))
	if err != nil {
		t.Fatalf("FireKeepAlive: %v", err)
	}

	if _, err := f.a.RecordKeepAliveProbe(t.Context(), run.ID, browser.SignInSignedOut, ""); err != nil {
		t.Fatalf("RecordKeepAliveProbe: %v", err)
	}

	launchedAndRunning(t, f.a, s.ComputeID, computeEpoch(t, f.a, s.ComputeID))
	endedSession(t, f.a, sessionOf(t, f.a, s.ID))

	// THE SAME KEEP-ALIVE SET AGAIN keeps the sign-out it found, its next slot and its
	// settings' id, so a run in flight still answers for it.
	before := keepAliveOf(t, f, c.ID)
	f.clock.advance(time.Minute)

	if got := f.set(t, c); got.SignIn != browser.SignInSignedOut || got.NeedsSignInAt.IsZero() ||
		!got.NextAt.Equal(before.NextAt) || got.Settings != before.Settings {
		t.Fatalf("the same keep-alive set again moved: %+v, was %+v", got, before)
	}

	f.clock.advance(time.Minute)

	changed, err := f.a.SetKeepAlive(t.Context(), KeepAliveSet{ApplicationID: f.app.ID, ContextID: c.ID,
		Every: 6 * time.Hour, Probe: browser.KeepAliveProbe{URL: "https://example.com/account",
			SignedIn: "#account", SignedOut: "form#login-form"}, NextAt: f.clock.Now(), By: "application"})
	if err != nil {
		t.Fatalf("SetKeepAlive: %v", err)
	}

	if changed.SignIn != "" || changed.SignOutVersion != "" || !changed.NeedsSignInAt.IsZero() ||
		!changed.ProbedAt.IsZero() {
		t.Fatalf("a changed probe kept what the old one found: %+v", changed)
	}

	// ITS NEXT SLOT RUNS on the version the old probe found signed out.
	if _, _, err := f.a.FireKeepAlive(t.Context(), f.fireOf(t, changed, time.Hour, 100)); err != nil {
		t.Errorf("the corrected probe's slot = %v, want it fired", err)
	}
}

// A KEEP-ALIVE THAT PROVED ITS SIGN-IN AND LOST ITS REFRESH SAYS SO, and tells nothing: its
// session ended before its save began, so its READY version stands, and it says it lost the
// save rather than that its probe proved no sign-in.
func TestAProvedSignInWhoseSessionEndedSaysItsSaveWasLost(t *testing.T) {
	f := newKeepAliveFixture(t)
	c := f.readyContext(t, "user-1")

	s, run, err := f.a.FireKeepAlive(t.Context(), f.fireOf(t, f.set(t, c), time.Minute, 100))
	if err != nil {
		t.Fatalf("FireKeepAlive: %v", err)
	}

	launchedAndRunning(t, f.a, s.ComputeID, computeEpoch(t, f.a, s.ComputeID))

	if err := f.a.MarkBrowserStarted(t.Context(), s.ID, sessionOf(t, f.a, s.ID).Epoch, BrowserStarted{Launch: "l1",
		Product: chrome158, Identity: `{"locale":"en-US"}`}); err != nil {
		t.Fatalf("MarkBrowserStarted: %v", err)
	}

	if _, err := f.a.RecordKeepAliveProbe(t.Context(), run.ID, browser.SignInSignedIn, ""); err != nil {
		t.Fatalf("RecordKeepAliveProbe: %v", err)
	}

	endedSession(t, f.a, sessionOf(t, f.a, s.ID))

	if ended := sessionOf(t, f.a, s.ID); !ended.SaveLost() || ended.Persist ||
		ended.Detail != browser.SaveLostDetail+saveLostWithCompute {
		t.Errorf("a proved sign-in whose session ended reads %q (persist %t), want its save lost", ended.Detail,
			ended.Persist)
	}

	for _, e := range eventsOf(t, f.a, f.app.ID) {
		if e.Type == appevent.ContextSaveFailed {
			t.Errorf("a keep-alive that began no save was told failed: %v", e.Data)
		}
	}
}

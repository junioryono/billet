package alloc

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/application"
	"github.com/junioryono/billet/internal/browser"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/workspace"
)

const (
	chosenIdentity = `{"locale":"en-US"}`
	pinnedIdentity = `{"chrome":"158.0.7600.12","locale":"en-US","cpus":2}`
	chrome158      = "Chrome/158.0.7600.12"
	aDigest        = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testStore      = "directory:/contexts"
)

// newContextAllocator is newBrowserAllocator's host registered at the contexts' wire, which
// every session's is above (BrowserPublicWireVersion).
func newContextAllocator(t *testing.T, now func() time.Time) (*Allocator, int64) {
	t.Helper()

	a, _ := newBrowserAllocator(t, now)

	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = max(ContextWireVersion, BrowserPublicWireVersion), max(ContextWireVersion,
		BrowserPublicWireVersion)
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces, reg.RunsBrowsers = true, true

	epoch, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	return a, epoch
}

// A CONTEXT'S SESSION IS PLACED ONLY WHERE ITS PROFILE CAN BE CARRIED, AND REFUSED WHAT A
// WORKSPACE IS (#1469): a host at the contexts' wire and below every session's runs no session
// of a context, nor any other; one at every session's wire runs both.
func TestAContextsSessionIsPlacedOnlyAtTheContextsWire(t *testing.T) {
	a, epoch := newBrowserAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	c := newContext(t, a, app, "user-1")

	// ABOVE THE CONTEXTS' WIRE AND BELOW EVERY SESSION'S, its fingerprint recorded, so only the
	// wire refuses it.
	below := testRegistration(wsHost, config.ProviderFirecracker)
	below.VCPU, below.Memory = 8, 16*config.GiB
	below.WireMax, below.WireVersion = BrowserPublicWireVersion-1, BrowserPublicWireVersion-1
	below.RunsWorkspaces, below.BuildsGoldens, below.GoldenStore = true, true, wsStore
	below.SuspendsWorkspaces, below.RunsBrowsers = true, true

	next, err := a.RegisterNode(t.Context(), below)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if err := a.RecordNodeFingerprint(t.Context(), wsHost, next, browserImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}

	if _, _, err := a.CreateBrowserSession(t.Context(), contextSessionRequest(t, a, app, g, c.ID, false)); !errors.Is(
		err, ErrNoCapacity) {
		t.Fatalf("a context's session on a host below every session's wire = %v, want ErrNoCapacity", err)
	}

	if _, _, err := a.CreateBrowserSession(t.Context(), aSessionRequest(app, g)); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("a session of no context there = %v, want ErrNoCapacity", err)
	}

	a2, epoch2 := newContextAllocator(t, nil)
	g2 := publishedBrowserGolden(t, a2, epoch2)
	app2 := newApp(t, a2)
	c2 := newContext(t, a2, app2, "user-1")

	if _, _, err := a2.CreateBrowserSession(t.Context(), contextSessionRequest(t, a2, app2, g2, c2.ID,
		false)); err != nil {
		t.Errorf("a context's session at the contexts' wire = %v, want it placed", err)
	}
}

// newContext is a context of app with one external id, and its data key recorded as the
// control plane records it: wrapped outside the ledger, recorded only while it stands.
func newContext(t *testing.T, a *Allocator, app Application, external string) browser.Context {
	t.Helper()

	c, err := a.CreateBrowserContext(t.Context(), BrowserContextRequest{ApplicationID: app.ID,
		ExternalID: external, Chosen: chosenIdentity})
	if err != nil {
		t.Fatalf("CreateBrowserContext: %v", err)
	}

	return c
}

// withDataKey records c's data key under the ledger's current key.
func withDataKey(t *testing.T, a *Allocator, ring sealing.Ring, keyID, contextID string) DataKey {
	t.Helper()

	id, err := sealing.NewID()
	if err != nil {
		t.Fatal(err)
	}

	p := DataKey{ID: id, Domain: contextsDomain, Owner: contextID, KeyID: keyID}

	if p.Wrapped, err = ring.WrapNewDataKey(t.Context(), sealing.DataKeyPlace{Domain: sealing.DomainBrowserContexts,
		Owner: contextID, DataKeyID: id, KeyID: keyID}); err != nil {
		t.Fatalf("wrap: %v", err)
	}

	dk, err := a.RecordBrowserContextDataKey(t.Context(), contextID, p)
	if err != nil {
		t.Fatalf("RecordBrowserContextDataKey: %v", err)
	}

	return dk
}

func contextOf(t *testing.T, a *Allocator, id string) BrowserContextView {
	t.Helper()

	v, err := a.BrowserContext(t.Context(), id)
	if err != nil {
		t.Fatalf("BrowserContext: %v", err)
	}

	return v
}

// contextSessionRequest asks for a session of app from c on g, as the controller would:
// on c's pin, its identity whole and learning nothing; off it, learning.
func contextSessionRequest(t *testing.T, a *Allocator, app Application, g workspace.Golden, contextID string,
	persist bool,
) BrowserSessionRequest {
	t.Helper()

	c := contextOf(t, a, contextID).Context
	req := aSessionRequest(app, g)
	req.ContextID, req.ContextEpoch, req.Persist, req.SaveTimeout = c.ID, c.Epoch, persist, 10*time.Minute

	if c.Pinned != "" && c.PinnedGoldenID == g.ID {
		req.Asked, req.Learn = c.Pinned, false
	}

	return req
}

// runningContextSession creates a session from c and records its start, as the
// controller does, its engine reporting Chrome 158.
func runningContextSession(t *testing.T, a *Allocator, req BrowserSessionRequest) browser.Session {
	t.Helper()

	s, c, err := a.CreateBrowserSession(t.Context(), req)
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	launchedAndRunning(t, a, c.ID, c.Epoch)

	if err := a.MarkBrowserStarted(t.Context(), s.ID, s.Epoch, BrowserStarted{Launch: "l1", Product: chrome158,
		Identity: pinnedIdentity}); err != nil {
		t.Fatalf("MarkBrowserStarted: %v", err)
	}

	return sessionOf(t, a, s.ID)
}

// savedVersion releases a running persisting session and carries its save through to a
// recorded profile, as the controller does, and answers the saving version.
func savedVersion(t *testing.T, a *Allocator, s browser.Session, dataKeyID string) browser.Version {
	t.Helper()

	if err := a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	versionID, err := newLeaseID()
	if err != nil {
		t.Fatal(err)
	}

	v, err := a.BeginContextSave(t.Context(), ContextSave{SessionID: s.ID, VersionID: versionID,
		ObjectKey: "objects/" + versionID, Store: testStore, DataKeyID: dataKeyID, SaveBy: time.Now().Add(10 * time.Minute)})
	if err != nil {
		t.Fatalf("BeginContextSave: %v", err)
	}

	if err := a.RecordContextSaved(t.Context(), v.ID, 4096, aDigest); err != nil {
		t.Fatalf("RecordContextSaved: %v", err)
	}

	return v
}

// endedSession proves s's compute gone, which ends it.
func endedSession(t *testing.T, a *Allocator, s browser.Session) {
	t.Helper()

	c, err := a.WorkspaceCompute(t.Context(), s.ComputeID)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	if err := a.MarkComputeGone(t.Context(), c.ID, c.Epoch, workspace.ProofInventoryAbsent, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}
}

// A CONTEXT IS ADMITTED AGAINST ITS APPLICATION'S QUOTA, ONE TO AN EXTERNAL ID: a second
// of the same id names the first, the quota names itself, and a deleted context's id is
// free again.
func TestAContextIsAdmittedByItsQuotaAndItsExternalIDOnce(t *testing.T) {
	a, _ := newContextAllocator(t, nil)
	app := newApp(t, a)

	two := 2
	if _, err := a.SetApplicationQuotas(t.Context(), app.ID, QuotaChange{Contexts: &two}, appCeilings,
		"operator ops"); err != nil {
		t.Fatalf("SetApplicationQuotas: %v", err)
	}

	first := newContext(t, a, app, "user-1")

	_, err := a.CreateBrowserContext(t.Context(), BrowserContextRequest{ApplicationID: app.ID, ExternalID: "user-1",
		Chosen: chosenIdentity})

	var exists *ContextExists
	if !errors.As(err, &exists) || exists.ID != first.ID {
		t.Fatalf("a second context of user-1 = %v, want ContextExists naming %s", err, first.ID)
	}

	newContext(t, a, app, "user-2")

	_, err = a.CreateBrowserContext(t.Context(), BrowserContextRequest{ApplicationID: app.ID, ExternalID: "user-3",
		Chosen: chosenIdentity})

	var exceeded *application.Exceeded
	if !errors.As(err, &exceeded) || exceeded.Which != application.QuotaContexts {
		t.Fatalf("a third context past a quota of two = %v, want the contexts quota", err)
	}

	if err := a.DeleteBrowserContext(t.Context(), first.ID, "application"); err != nil {
		t.Fatalf("DeleteBrowserContext: %v", err)
	}

	// DELETED, IT IS GONE FROM EVERY READ, and its id and its place in the quota are free.
	if _, err := a.BrowserContext(t.Context(), first.ID); !errors.Is(err, ErrBrowserContextNotFound) {
		t.Errorf("a deleted context reads %v, want ErrBrowserContextNotFound", err)
	}

	again := newContext(t, a, app, "user-1")
	if again.ID == first.ID {
		t.Error("a context made again of a deleted one's id has its id")
	}

	got, err := a.BrowserContextByExternalID(t.Context(), app.ID, "user-1")
	if err != nil || got.Context.ID != again.ID || got.Status != browser.StatusEmpty {
		t.Errorf("user-1 reads %+v, %v; want the new context, empty", got.Context, err)
	}

	for name, req := range map[string]BrowserContextRequest{
		"stealth":             {ApplicationID: app.ID, ExternalID: "u", Chosen: chosenIdentity, Stealth: true},
		"no identity":         {ApplicationID: app.ID, ExternalID: "u"},
		"a padded id":         {ApplicationID: app.ID, ExternalID: " u", Chosen: chosenIdentity},
		"an egress pool past": {ApplicationID: app.ID, ExternalID: "u", Chosen: chosenIdentity, EgressPool: strings.Repeat("p", 65)},
	} {
		if _, err := a.CreateBrowserContext(t.Context(), req); !errors.Is(err, ErrBrowserContextRefused) {
			t.Errorf("a context with %s = %v, want ErrBrowserContextRefused", name, err)
		}
	}
}

// CONCURRENT PERSISTING STARTS NEVER BOTH HOLD A CONTEXT: the writer is read and the
// session recorded in one transaction, so exactly one of sixteen is its writer, and every
// other is told it is locked.
func TestConcurrentWritersNeverBothHoldAContext(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	c := newContext(t, a, app, "user-1")

	req := contextSessionRequest(t, a, app, g, c.ID, true)

	const attempts = 16

	var (
		wg              sync.WaitGroup
		granted, locked atomic.Int32
	)

	for range attempts {
		wg.Add(1)

		go func() {
			defer wg.Done()

			_, _, err := a.CreateBrowserSession(t.Context(), req)

			switch {
			case err == nil:
				granted.Add(1)
			case errors.Is(err, ErrContextLocked):
				locked.Add(1)
			default:
				t.Errorf("CreateBrowserSession: %v", err)
			}
		}()
	}

	wg.Wait()

	if granted.Load() != 1 || locked.Load() != attempts-1 {
		t.Errorf("granted %d and locked %d of %d, want exactly one writer", granted.Load(), locked.Load(), attempts)
	}

	// ONE THAT DOES NOT PERSIST IS NOT A WRITER, and starts beside it.
	if _, _, err := a.CreateBrowserSession(t.Context(), contextSessionRequest(t, a, app, g, c.ID, false)); err != nil {
		t.Errorf("a session that does not persist beside a writer = %v, want it admitted", err)
	}

	if got := contextOf(t, a, c.ID); got.Status != browser.StatusLocked || got.Writer == nil {
		t.Errorf("a context with a writer reads %s", got.Status)
	}
}

// A PERSISTING START WHILE A SAVE IS IN FLIGHT IS TOLD HOW LONG TO WAIT, at least a second
// and at most thirty; one that does not persist starts from the READY version before it;
// and once the save is READY a persisting start is admitted from it.
func TestAPersistingStartMidSaveWaitsAndOneThatDoesNotStartsFromTheReadyVersion(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	a, epoch := newContextAllocator(t, clock)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	first := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))

	if err := a.RequestBrowserRelease(t.Context(), first.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	// ASKED TO RELEASE, BEFORE ITS SAVE BEGAN: the wait is the release's own bound, held to
	// thirty seconds.
	_, _, err := a.CreateBrowserSession(t.Context(), contextSessionRequest(t, a, app, g, c.ID, true))

	var notReady *ContextNotReady
	if !errors.As(err, &notReady) || !errors.Is(err, ErrContextNotReady) || notReady.RetryAfter != 30*time.Second {
		t.Fatalf("a persisting start mid-save = %v, want ContextNotReady of 30s", err)
	}

	if got := contextOf(t, a, c.ID); got.Status != browser.StatusSaving {
		t.Errorf("a context whose writer is releasing reads %s, want saving", got.Status)
	}

	versionID, err := newLeaseID()
	if err != nil {
		t.Fatal(err)
	}

	v, err := a.BeginContextSave(t.Context(), ContextSave{SessionID: first.ID, VersionID: versionID,
		ObjectKey: "objects/" + versionID, Store: testStore, DataKeyID: dk.ID, SaveBy: now.Add(5 * time.Second)})
	if err != nil {
		t.Fatalf("BeginContextSave: %v", err)
	}

	// ITS SAVE BEGUN, THE WAIT IS THE SAVE'S OWN BOUND, never less than a second.
	_, _, err = a.CreateBrowserSession(t.Context(), contextSessionRequest(t, a, app, g, c.ID, true))
	if !errors.As(err, &notReady) || notReady.RetryAfter != 5*time.Second {
		t.Fatalf("a persisting start during a begun save = %v, want ContextNotReady of 5s", err)
	}

	now = now.Add(4500 * time.Millisecond)

	_, _, err = a.CreateBrowserSession(t.Context(), contextSessionRequest(t, a, app, g, c.ID, true))
	if !errors.As(err, &notReady) || notReady.RetryAfter != time.Second {
		t.Fatalf("a persisting start half a second from the save's bound = %v, want ContextNotReady of 1s", err)
	}

	// ONE THAT DOES NOT PERSIST STARTS AT ONCE, from no READY version: there is none yet.
	reader, _, err := a.CreateBrowserSession(t.Context(), contextSessionRequest(t, a, app, g, c.ID, false))
	if err != nil || reader.FromVersion != "" {
		t.Fatalf("a session that does not persist mid-save = %+v, %v; want it from no version", reader, err)
	}

	if err := a.RecordContextSaved(t.Context(), v.ID, 4096, aDigest); err != nil {
		t.Fatalf("RecordContextSaved: %v", err)
	}

	if err := a.MarkContextVersionReady(t.Context(), v.ID, 8192, dk.ID); err != nil {
		t.Fatalf("MarkContextVersionReady: %v", err)
	}

	endedSession(t, a, first)

	next, _, err := a.CreateBrowserSession(t.Context(), contextSessionRequest(t, a, app, g, c.ID, true))
	if err != nil || next.FromVersion != v.ID {
		t.Errorf("a persisting start after the save = %+v, %v; want it from version %s", next, err, v.ID)
	}
}

// A VERSION IS READY ONLY ONCE VERIFIED, AND THEN PINS ITS CONTEXT: the context's READY
// version moves to it, the one before is superseded, and the context is pinned to the
// golden, Chrome build and identity it was written with.
func TestAReadyVersionSupersedesTheLastAndPinsItsContext(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	first := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))

	// A RUNNING WRITER SAVES NOTHING until its release is asked.
	if _, err := a.BeginContextSave(t.Context(), ContextSave{SessionID: first.ID,
		VersionID: strings.Repeat("e", 32), ObjectKey: "o", Store: testStore, DataKeyID: dk.ID, SaveBy: time.Now()}); !errors.Is(err,
		ErrBadTransition) {
		t.Fatalf("a save of a running session = %v, want ErrBadTransition", err)
	}

	v1 := savedVersion(t, a, first, dk.ID)

	// ASKED AGAIN, THE SAME SAVE.
	again, err := a.BeginContextSave(t.Context(), ContextSave{SessionID: first.ID, VersionID: strings.Repeat("f", 32),
		ObjectKey: "other", Store: testStore, DataKeyID: dk.ID, SaveBy: time.Now()})
	if err != nil || again.ID != v1.ID {
		t.Fatalf("a save asked again = %+v, %v; want version %s", again, err, v1.ID)
	}

	if got := contextOf(t, a, c.ID); got.Context.ReadyVersion != "" || got.Context.Pinned != "" {
		t.Fatalf("a save not yet verified made its context ready: %+v", got.Context)
	}

	if err := a.MarkContextVersionReady(t.Context(), v1.ID, 8192, dk.ID); err != nil {
		t.Fatalf("MarkContextVersionReady: %v", err)
	}

	// READY, AND STILL ITS WRITER'S until the writer's compute is proved gone: no other
	// persisting session is its writer before then.
	got := contextOf(t, a, c.ID)
	if got.Context.ReadyVersion != v1.ID || got.Context.Pinned != pinnedIdentity ||
		got.Context.PinnedGoldenID != g.ID || got.Context.PinnedChrome != "158.0.7600.12" ||
		got.Status != browser.StatusSaving {
		t.Fatalf("a context with a READY version reads %+v, %s", got.Context, got.Status)
	}

	endedSession(t, a, first)

	if got := contextOf(t, a, c.ID); got.Status != browser.StatusReady {
		t.Errorf("a context whose writer ended reads %s, want ready", got.Status)
	}

	// PINNED, A SESSION ON ITS GOLDEN SENDS THE PINNED IDENTITY WHOLE AND LEARNS NOTHING.
	// Each half of that refuses on its own: one that learns while asking the pinned
	// identity, and one that learns nothing while asking another.
	learning := contextSessionRequest(t, a, app, g, c.ID, true)
	learning.Learn = true

	elsewhere := contextSessionRequest(t, a, app, g, c.ID, true)
	elsewhere.Asked = `{"locale":"fr-FR"}`

	for name, req := range map[string]BrowserSessionRequest{"learning": learning, "asking another": elsewhere} {
		if _, _, err := a.CreateBrowserSession(t.Context(), req); !errors.Is(err, ErrBrowserRefused) ||
			!strings.Contains(err.Error(), "sends its pinned identity and learns nothing") {
			t.Errorf("a session %s on its context's pinned golden = %v, want the pin's refusal", name, err)
		}
	}

	// THE CALLER'S READING OF THE CONTEXT IS FENCED: an epoch it moved past is refused.
	stale := contextSessionRequest(t, a, app, g, c.ID, true)
	stale.ContextEpoch--

	if _, _, err := a.CreateBrowserSession(t.Context(), stale); !errors.Is(err, ErrFenced) {
		t.Errorf("a session from a context read before it moved = %v, want ErrFenced", err)
	}

	second := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
	if second.FromVersion != v1.ID || second.Learn || second.Asked != pinnedIdentity {
		t.Fatalf("a session from a pinned context reads from %q learning %v asking %q", second.FromVersion,
			second.Learn, second.Asked)
	}

	// AN APPLICATION'S LIST OF ITS SESSIONS READS THEM WHOLE, its context's words included.
	listed, err := a.BrowserSessionsOf(t.Context(), app.ID, false, 10)
	if err != nil {
		t.Fatalf("BrowserSessionsOf: %v", err)
	}

	if i := slices.IndexFunc(listed, func(s browser.Session) bool { return s.ID == second.ID }); i < 0 ||
		!listed[i].Persist || listed[i].FromVersion != v1.ID {
		t.Errorf("the application's list reads %+v, want the session persisting from %s", listed, v1.ID)
	}

	v2 := savedVersion(t, a, second, dk.ID)

	// THE VERSION BEFORE IS KEPT WHILE A SESSION STARTED FROM IT IS OPEN.
	blobs, err := a.ContextBlobsToRemove(t.Context(), testStore, 10)
	if err != nil || len(blobs) != 0 {
		t.Fatalf("objects to remove before the second is ready: %v, %v", blobs, err)
	}

	if err := a.MarkContextVersionReady(t.Context(), v2.ID, 8192, dk.ID); err != nil {
		t.Fatalf("MarkContextVersionReady: %v", err)
	}

	if old, err := a.BrowserContextVersion(t.Context(), v1.ID); err != nil || old.State != browser.VersionSuperseded {
		t.Fatalf("the version before reads %s, %v; want superseded", old.State, err)
	}

	if blobs, err = a.ContextBlobsToRemove(t.Context(), testStore, 10); err != nil || len(blobs) != 0 {
		t.Fatalf("a superseded version's object listed while a session from it is open: %v, %v", blobs, err)
	}

	endedSession(t, a, second)

	blobs, err = a.ContextBlobsToRemove(t.Context(), testStore, 10)
	if err != nil || len(blobs) != 1 || blobs[0].VersionID != v1.ID {
		t.Fatalf("objects to remove once no session reads the old version: %v, %v; want %s's", blobs, err, v1.ID)
	}

	if err := a.MarkContextBlobGone(t.Context(), v1.ID); err != nil {
		t.Fatalf("MarkContextBlobGone: %v", err)
	}

	if _, err := a.ForgetGoneContexts(t.Context(), 10); err != nil {
		t.Fatalf("ForgetGoneContexts: %v", err)
	}

	if _, err := a.BrowserContextVersion(t.Context(), v1.ID); !errors.Is(err, ErrBrowserContextNotFound) {
		t.Errorf("a superseded version whose object is gone reads %v, want it forgotten", err)
	}

	if ready, err := a.BrowserContextVersion(t.Context(), v2.ID); err != nil || ready.State != browser.VersionReady {
		t.Errorf("the READY version reads %+v, %v", ready, err)
	}
}

// A DELETE RACING A SAVE NEVER LEAVES A READY VERSION OR A DATA KEY: a context a writer
// holds is not deleted, its application's removal deletes it anyway and shreds its data
// key, the save in flight settles failed, and no data key is recorded for it again.
func TestADeleteRacingASaveLeavesNoReadyVersionAndNoDataKey(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	s := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))

	if err := a.DeleteBrowserContext(t.Context(), c.ID, "application"); !errors.Is(err, ErrContextLocked) {
		t.Fatalf("deleting a context a writer holds = %v, want ErrContextLocked", err)
	}

	v := savedVersion(t, a, s, dk.ID)

	if _, err := a.RemoveApplication(t.Context(), app.ID, "operator ops"); err != nil {
		t.Fatalf("RemoveApplication: %v", err)
	}

	if _, err := a.ExistingDataKey(t.Context(), contextsDomain, c.ID); !errors.Is(err, ErrNoDataKey) {
		t.Fatalf("a removed application's context's data key: %v, want shredded", err)
	}

	if err := a.MarkContextVersionReady(t.Context(), v.ID, 8192, dk.ID); !errors.Is(err, ErrContextVersionRefused) {
		t.Fatalf("a save made ready after its context was deleted = %v, want ErrContextVersionRefused", err)
	}

	if got, err := a.BrowserContextVersion(t.Context(), v.ID); err != nil || got.State != browser.VersionFailed ||
		!strings.Contains(got.Reason, "deleted while it was saved") {
		t.Errorf("the refused version reads %+v, %v; want failed as its context's deletion", got, err)
	}

	// NO DATA KEY IS RECORDED FOR IT AGAIN, whatever was prepared before the deletion.
	id, err := sealing.NewID()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.RecordBrowserContextDataKey(t.Context(), c.ID, DataKey{ID: id, Domain: contextsDomain,
		Owner: c.ID, KeyID: keyID, Wrapped: "wrapped"}); !errors.Is(err, ErrBrowserContextNotFound) {
		t.Errorf("a data key recorded for a deleted context = %v, want ErrBrowserContextNotFound", err)
	}

	events, err := a.SealingEvents(t.Context(), 10)
	if err != nil || len(events) == 0 || events[0].Kind != SealingEventShred || !strings.Contains(events[0].Detail,
		"1 contexts deleted") {
		t.Errorf("the removal's shred was recorded as %+v, %v", events, err)
	}
}

// A SAVE STILL IN FLIGHT WHEN ITS COMPUTE IS PROVED GONE FAILS, in the transaction that
// recorded the proof: its profile went with the compute.
func TestASaveWhoseComputeIsGoneFails(t *testing.T) {
	var ahead atomic.Int64

	a, epoch := newContextAllocator(t, func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) })
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	s := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
	v := savedVersion(t, a, s, dk.ID)

	endedSession(t, a, s)

	got, err := a.BrowserContextVersion(t.Context(), v.ID)
	if err != nil || got.State != browser.VersionFailed || !strings.Contains(got.Reason, "compute ended") {
		t.Fatalf("a save whose compute is gone reads %+v, %v; want failed", got, err)
	}

	if ended := sessionOf(t, a, s.ID); !strings.Contains(ended.Detail, "released without its save") {
		t.Errorf("the session whose save went with its compute reads %q", ended.Detail)
	}

	view := contextOf(t, a, c.ID)
	if view.Status != browser.StatusFailed || view.Context.ReadyVersion != "" || view.Writer != nil {
		t.Errorf("its context reads %s with %+v", view.Status, view.Context)
	}

	// A FAILED SAVE'S OBJECT IS LEFT FOR AN HOUR, so a put in flight never lands after it.
	if blobs, err := a.ContextBlobsToRemove(t.Context(), testStore, 10); err != nil || len(blobs) != 0 {
		t.Errorf("a failed version's object listed at once: %v, %v", blobs, err)
	}

	// An hour after it failed, and its save still bounded, it is left: a put begun within
	// the bound may yet land.
	ahead.Store(int64(time.Hour + time.Minute))

	if blobs, err := a.ContextBlobsToRemove(t.Context(), testStore, 10); err != nil || len(blobs) != 0 {
		t.Errorf("a failed version's object listed within its save's bound and grace: %v, %v", blobs, err)
	}

	// AN HOUR PAST BOTH, it is listed.
	ahead.Store(int64(10*time.Minute + time.Hour + time.Minute))

	if blobs, err := a.ContextBlobsToRemove(t.Context(), testStore, 10); err != nil || len(blobs) != 1 ||
		blobs[0].VersionID != v.ID {
		t.Errorf("a failed version's object past its grace listed %v, %v; want it", blobs, err)
	}

	if err := a.MarkContextVersionReady(t.Context(), v.ID, 8192, dk.ID); !errors.Is(err, ErrBadTransition) {
		t.Errorf("a failed version made ready = %v, want ErrBadTransition", err)
	}
}

// THE PIN NEVER MOVES TO AN OLDER CHROME: a version written by an older build than its
// context is pinned to is refused and failed, and the READY version is kept.
func TestThePinNeverMovesToAnOlderChrome(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	first := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
	v1 := savedVersion(t, a, first, dk.ID)

	if err := a.MarkContextVersionReady(t.Context(), v1.ID, 8192, dk.ID); err != nil {
		t.Fatalf("MarkContextVersionReady: %v", err)
	}

	endedSession(t, a, first)

	// THE PINNED GOLDEN RETIRED, A SESSION RUNS OFF IT, LEARNING, and its engine reports
	// an older Chrome.
	if err := a.RetireGolden(t.Context(), g.ID); err != nil {
		t.Fatalf("RetireGolden: %v", err)
	}

	g2 := publishedBrowserGolden(t, a, epoch)

	req := contextSessionRequest(t, a, app, g2, c.ID, true)
	if !req.Learn {
		t.Fatal("a session off its context's pin does not learn")
	}

	s, cmp, err := a.CreateBrowserSession(t.Context(), req)
	if err != nil {
		t.Fatalf("a session off a retired pin = %v, want it admitted", err)
	}

	launchedAndRunning(t, a, cmp.ID, cmp.Epoch)

	if err := a.MarkBrowserStarted(t.Context(), s.ID, s.Epoch, BrowserStarted{Launch: "l2",
		Product: "Chrome/157.0.7000.1", Identity: pinnedIdentity}); err != nil {
		t.Fatalf("MarkBrowserStarted: %v", err)
	}

	v2 := savedVersion(t, a, sessionOf(t, a, s.ID), dk.ID)

	if err := a.MarkContextVersionReady(t.Context(), v2.ID, 8192, dk.ID); !errors.Is(err, ErrContextVersionRefused) {
		t.Fatalf("a version written by an older Chrome made ready = %v, want ErrContextVersionRefused", err)
	}

	got := contextOf(t, a, c.ID).Context
	if got.ReadyVersion != v1.ID || got.PinnedChrome != "158.0.7600.12" || got.PinnedGoldenID != g.ID {
		t.Errorf("the context moved to an older Chrome: %+v", got)
	}
}

// THE PIN HOLDS WHILE ITS GOLDEN IS PUBLISHED: a session of a pinned context on another
// golden is refused while the pinned one is published.
func TestAPinnedContextRunsOnItsGoldenWhileItIsPublished(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	first := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
	v := savedVersion(t, a, first, dk.ID)

	if err := a.MarkContextVersionReady(t.Context(), v.ID, 8192, dk.ID); err != nil {
		t.Fatalf("MarkContextVersionReady: %v", err)
	}

	endedSession(t, a, first)

	g2 := publishedBrowserGolden(t, a, epoch)

	if _, _, err := a.CreateBrowserSession(t.Context(), contextSessionRequest(t, a, app, g2, c.ID, false)); !errors.Is(
		err, ErrBrowserRefused) || !strings.Contains(err.Error(), "while it is published") {
		t.Errorf("a session of a pinned context off its published golden = %v, want the pin held", err)
	}

	// OFF ITS PIN, A SESSION LEARNS: one that would send a whole identity is refused.
	sending := contextSessionRequest(t, a, app, g2, c.ID, false)
	sending.Learn = false

	if _, _, err := a.CreateBrowserSession(t.Context(), sending); !errors.Is(err, ErrBrowserRefused) ||
		!strings.Contains(err.Error(), "learns the guest's own fields") {
		t.Errorf("a session off its context's pin that learns nothing = %v, want it refused as that", err)
	}

	// ANOTHER APPLICATION'S CONTEXT, AND A DELETED ONE, ARE NONE.
	other, err := a.CreateApplication(t.Context(), NewApplication{Name: "other",
		Owner:  ApplicationOwner{ID: 4243, Login: "other", Type: "Organization"},
		Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"})
	if err != nil {
		t.Fatalf("CreateApplication: %v", err)
	}

	foreign := contextSessionRequest(t, a, other, g, c.ID, false)
	if _, _, err := a.CreateBrowserSession(t.Context(), foreign); !errors.Is(err, ErrBrowserContextNotFound) {
		t.Errorf("a session of another application's context = %v, want ErrBrowserContextNotFound", err)
	}

	gone := newContext(t, a, app, "user-2")
	req := contextSessionRequest(t, a, app, g2, gone.ID, false)

	if err := a.DeleteBrowserContext(t.Context(), gone.ID, "application"); err != nil {
		t.Fatalf("DeleteBrowserContext: %v", err)
	}

	if _, _, err := a.CreateBrowserSession(t.Context(), req); !errors.Is(err, ErrBrowserContextNotFound) {
		t.Errorf("a session of a deleted context = %v, want ErrBrowserContextNotFound", err)
	}
}

// A DELETED CONTEXT'S OBJECTS ARE REMOVED, AND THEN ITS ROWS: every settled version is
// listed, and the context is forgotten once none is left.
func TestADeletedContextsObjectsAndRowsAreRemoved(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	s := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
	v := savedVersion(t, a, s, dk.ID)

	if err := a.MarkContextVersionReady(t.Context(), v.ID, 8192, dk.ID); err != nil {
		t.Fatalf("MarkContextVersionReady: %v", err)
	}

	endedSession(t, a, s)

	if err := a.DeleteBrowserContext(t.Context(), c.ID, "application"); err != nil {
		t.Fatalf("DeleteBrowserContext: %v", err)
	}

	if _, err := a.ExistingDataKey(t.Context(), contextsDomain, c.ID); !errors.Is(err, ErrNoDataKey) {
		t.Fatalf("a deleted context's data key: %v, want shredded", err)
	}

	blobs, err := a.ContextBlobsToRemove(t.Context(), testStore, 10)
	if err != nil || len(blobs) != 1 || blobs[0].VersionID != v.ID || blobs[0].ObjectKey != v.ObjectKey {
		t.Fatalf("a deleted context's objects to remove: %v, %v", blobs, err)
	}

	// NOT FORGOTTEN WHILE AN OBJECT MAY BE LEFT.
	if n, err := a.ForgetGoneContexts(t.Context(), 10); err != nil || n != 0 {
		t.Fatalf("a deleted context with its object unproved gone was forgotten: %d, %v", n, err)
	}

	if err := a.MarkContextBlobGone(t.Context(), v.ID); err != nil {
		t.Fatalf("MarkContextBlobGone: %v", err)
	}

	if n, err := a.ForgetGoneContexts(t.Context(), 10); err != nil || n != 1 {
		t.Errorf("a deleted context whose objects are gone: forgot %d, %v; want 1", n, err)
	}
}

// A VERSION IS MADE READY ONLY UNDER THE DATA KEY IT WAS SEALED UNDER: a commit naming
// another is refused and fails the version, and the context stays as it was.
func TestAVersionSealedUnderAnotherDataKeyIsNeverReady(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	s := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
	v := savedVersion(t, a, s, dk.ID)

	if err := a.MarkContextVersionReady(t.Context(), v.ID, 8192, strings.Repeat("e", 32)); !errors.Is(err,
		ErrContextVersionRefused) {
		t.Fatalf("a version made ready under another data key = %v, want ErrContextVersionRefused", err)
	}

	got, err := a.BrowserContextVersion(t.Context(), v.ID)
	if err != nil || got.State != browser.VersionFailed ||
		!strings.Contains(got.Reason, "not the one it was sealed under") {
		t.Errorf("the refused version reads %+v, %v; want failed as another key's", got, err)
	}

	if got := sessionOf(t, a, s.ID); !strings.Contains(got.Detail, "released without its save") ||
		!strings.Contains(got.Detail, "not the one it was sealed under") {
		t.Errorf("the session whose save was refused reads %q, want it released without its save", got.Detail)
	}

	if view := contextOf(t, a, c.ID); view.Context.ReadyVersion != "" || view.Context.Pinned != "" {
		t.Errorf("a refused version moved its context: %+v", view.Context)
	}
}

// A SAVE A SESSION WAS TOLD IT LOST IS LOST FOR GOOD: once released without its save, no
// save of it begins later, whatever bound a later pass or controller holds it to, and its
// context has no writer, so another session may persist it at once.
func TestALostSaveIsNeverBegunLater(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	s := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))

	if err := a.RequestBrowserRelease(t.Context(), s.ID, browser.ReleaseExplicit, "application"); err != nil {
		t.Fatalf("RequestBrowserRelease: %v", err)
	}

	if err := a.ReleasedWithoutSave(t.Context(), s.ID, "its bound passed before a data key could be had"); err != nil {
		t.Fatalf("ReleasedWithoutSave: %v", err)
	}

	versionID, err := newLeaseID()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.BeginContextSave(t.Context(), ContextSave{SessionID: s.ID, VersionID: versionID,
		ObjectKey: "objects/" + versionID, Store: testStore, DataKeyID: dk.ID,
		SaveBy: time.Now().Add(time.Hour)}); !errors.Is(err, ErrBrowserContextRefused) {
		t.Errorf("a save begun after the session was told it lost it = %v, want ErrBrowserContextRefused", err)
	}

	got := sessionOf(t, a, s.ID)
	if got.Persist || !strings.Contains(got.Detail, "released without its save") {
		t.Errorf("the session reads persist %t, %q", got.Persist, got.Detail)
	}

	if view := contextOf(t, a, c.ID); view.Writer != nil {
		t.Errorf("a session that lost its save is still its context's writer: %+v", view.Writer)
	}

	// ANOTHER PERSISTING SESSION IS ITS WRITER NOW.
	runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
}

// A SAVE BEGUN WHEN ITS SESSION IS TOLD IT LOST IT FAILS WITH IT: the loss is one answer,
// never a version still saving beside a session that says it was released without it.
func TestALostSaveFailsTheVersionAlreadyBegun(t *testing.T) {
	a, epoch := newContextAllocator(t, nil)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	s := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
	v := savedVersion(t, a, s, dk.ID)

	if err := a.ReleasedWithoutSave(t.Context(), s.ID, "its bound passed"); err != nil {
		t.Fatalf("ReleasedWithoutSave: %v", err)
	}

	got, err := a.BrowserContextVersion(t.Context(), v.ID)
	if err != nil || got.State != browser.VersionFailed || got.Reason != "its bound passed" {
		t.Errorf("the version begun reads %+v, %v; want failed for the same reason", got, err)
	}

	if err := a.MarkContextVersionReady(t.Context(), v.ID, 8192, dk.ID); !errors.Is(err, ErrBadTransition) {
		t.Errorf("the lost save made ready = %v, want ErrBadTransition", err)
	}
}

// A PERSISTING SESSION WHOSE COMPUTE IS PROVED GONE BEFORE ITS SAVE BEGAN LOST IT TOO: it
// ran, its profile went with its compute, and it says so and persists no more; one whose
// save was kept says nothing of a loss.
func TestASessionGoneBeforeItsSaveBeganLostIt(t *testing.T) {
	a, epoch := newContextAllocator(t, time.Now)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	lost := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
	endedSession(t, a, lost)

	if got := sessionOf(t, a, lost.ID); got.Persist || !got.SaveLost() {
		t.Errorf("a session gone before its save began reads persist %t, %q; want its save lost", got.Persist,
			got.Detail)
	}

	kept := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
	v := savedVersion(t, a, kept, dk.ID)

	if err := a.MarkContextVersionReady(t.Context(), v.ID, 8192, dk.ID); err != nil {
		t.Fatalf("MarkContextVersionReady: %v", err)
	}

	endedSession(t, a, kept)

	if got := sessionOf(t, a, kept.ID); !got.Persist || got.SaveLost() {
		t.Errorf("a session whose save was kept reads persist %t, %q; want no loss", got.Persist, got.Detail)
	}
}

// ANOTHER APPLICATION'S CONTEXT IS NONE TO AN APPLICATION'S READ, told before anything it
// holds is read; its own is read whole.
func TestAnApplicationReadsOnlyItsOwnContext(t *testing.T) {
	a, _ := newContextAllocator(t, time.Now)
	app, other := newApp(t, a), newApp2(t, a)
	c := newContext(t, a, app, "user-1")

	if v, err := a.BrowserContextOf(t.Context(), app.ID, c.ID); err != nil || v.Context.ID != c.ID {
		t.Errorf("an application's read of its own context = %+v, %v", v.Context, err)
	}

	if _, err := a.BrowserContextOf(t.Context(), other.ID, c.ID); !errors.Is(err, ErrBrowserContextNotFound) {
		t.Errorf("another application's read of the context = %v, want ErrBrowserContextNotFound", err)
	}

	if _, err := a.BrowserContextOf(t.Context(), "", c.ID); !errors.Is(err, ErrBrowserContextNotFound) {
		t.Errorf("a read naming no application = %v, want ErrBrowserContextNotFound", err)
	}
}

// AN APPLICATION DELETES ONLY ITS OWN CONTEXT, told in the transaction that deletes, and is
// answered the context as it stood with the deletion's time.
func TestAnApplicationDeletesOnlyItsOwnContext(t *testing.T) {
	a, _ := newContextAllocator(t, time.Now)
	app, other := newApp(t, a), newApp2(t, a)
	c := newContext(t, a, app, "user-1")

	if _, err := a.DeleteBrowserContextOf(t.Context(), other.ID, c.ID, "application"); !errors.Is(err,
		ErrBrowserContextNotFound) {
		t.Errorf("another application's deletion = %v, want ErrBrowserContextNotFound", err)
	}

	if v := contextOf(t, a, c.ID); !v.Context.Stands() {
		t.Fatalf("another application's deletion deleted the context: %+v", v.Context)
	}

	v, err := a.DeleteBrowserContextOf(t.Context(), app.ID, c.ID, "application")
	if err != nil || v.Context.ID != c.ID || v.Context.DeletedAt.IsZero() || v.Status != browser.StatusEmpty {
		t.Fatalf("the application's deletion = %+v, %v; want its context with when it was deleted", v, err)
	}

	if _, err := a.BrowserContext(t.Context(), c.ID); !errors.Is(err, ErrBrowserContextNotFound) {
		t.Errorf("the deleted context reads %v, want ErrBrowserContextNotFound", err)
	}
}

// A SESSION THAT NEVER STARTED LOST NO SAVE, AND ONE WHOSE CONTEXT WAS DELETED LOST IT TO
// THAT: one never started had no profile, and persists no more; one whose context was
// deleted with its application says so, as the controller does when it finds the context
// gone.
func TestAContextsDeletionIsTheLossItSaysAndNoOther(t *testing.T) {
	a, epoch := newContextAllocator(t, time.Now)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	c := newContext(t, a, app, "user-1")

	never, _, err := a.CreateBrowserSession(t.Context(), contextSessionRequest(t, a, app, g, c.ID, true))
	if err != nil {
		t.Fatalf("CreateBrowserSession: %v", err)
	}

	endedSession(t, a, never)

	if got := sessionOf(t, a, never.ID); got.Persist || got.SaveLost() || got.State != browser.StateFailed {
		t.Errorf("a session that never started reads %s, persist %t, %q; want failed, no persisting, no loss",
			got.State, got.Persist, got.Detail)
	}

	running := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))

	if _, err := a.RemoveApplication(t.Context(), app.ID, "operator ops"); err != nil {
		t.Fatalf("RemoveApplication: %v", err)
	}

	endedSession(t, a, running)

	if got := sessionOf(t, a, running.ID); got.Persist || got.Detail != browser.SaveLostDetail+saveLostWithContext {
		t.Errorf("a session whose context was deleted with its application reads persist %t, %q; want its "+
			"save lost to the deletion", got.Persist, got.Detail)
	}
}

// A READY POINTER THAT IS NOT ITS CONTEXT'S OWN IS A LEDGER NOT AS BILLET WROTE IT: a read
// of the context is could-not-tell, never another context's version answered; a save of it
// never retires the other context's READY version; and the context is still deleted, its
// answer naming no ready version.
func TestAReadyPointerThatIsNotItsOwnRetiresNothing(t *testing.T) {
	a, epoch := newContextAllocator(t, time.Now)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)

	two := 2
	if _, err := a.SetApplicationQuotas(t.Context(), app.ID, QuotaChange{Contexts: &two}, appCeilings,
		"operator ops"); err != nil {
		t.Fatalf("SetApplicationQuotas: %v", err)
	}

	mine, theirs := newContext(t, a, app, "user-1"), newContext(t, a, app, "user-2")
	mineKey, theirsKey := withDataKey(t, a, ring, keyID, mine.ID), withDataKey(t, a, ring, keyID, theirs.ID)

	writer := runningContextSession(t, a, contextSessionRequest(t, a, app, g, theirs.ID, true))
	ready := savedVersion(t, a, writer, theirsKey.ID)

	if err := a.MarkContextVersionReady(t.Context(), ready.ID, 8192, theirsKey.ID); err != nil {
		t.Fatalf("MarkContextVersionReady: %v", err)
	}

	endedSession(t, a, writer)

	// A WRITER OF MINE, ADMITTED BEFORE THE POINTER WENT WRONG, with its save recorded.
	s := runningContextSession(t, a, contextSessionRequest(t, a, app, g, mine.ID, true))
	v := savedVersion(t, a, s, mineKey.ID)

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "UPDATE browser_contexts SET ready_version = '"+ready.ID+
			"' WHERE id = '"+mine.ID+"'")

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := a.BrowserContext(t.Context(), mine.ID); err == nil ||
		errors.Is(err, ErrBrowserContextNotFound) {
		t.Errorf("a context whose ready pointer is another's reads %v, want could-not-tell", err)
	}

	if err := a.MarkContextVersionReady(t.Context(), v.ID, 8192, mineKey.ID); !errors.Is(err, ErrContextVersionRefused) {
		t.Errorf("a save over another context's READY version = %v, want ErrContextVersionRefused", err)
	}

	if got, err := a.BrowserContextVersion(t.Context(), v.ID); err != nil || got.State != browser.VersionFailed {
		t.Errorf("the refused save reads %+v, %v; want it failed at once", got, err)
	}

	if got, err := a.BrowserContextVersion(t.Context(), ready.ID); err != nil || got.State != browser.VersionReady {
		t.Errorf("the other context's READY version reads %+v, %v; want it READY still", got, err)
	}

	endedSession(t, a, s)

	view, err := a.DeleteBrowserContextOf(t.Context(), app.ID, mine.ID, "application")
	if err != nil || view.Ready != nil || view.Context.DeletedAt.IsZero() {
		t.Errorf("the deletion of a context whose ready pointer is another's = %+v, %v; want it deleted", view, err)
	}
}

// A LIVE VIEW OF A SESSION OF A CONTEXT NEEDS browser:contexts: the view shows, and takes
// input into, the context's sign-in, so a key without it mints none, and a session of no
// context needs only browser:live-view.
func TestALiveViewOfAContextsSessionNeedsTheContextsScope(t *testing.T) {
	a, epoch := newContextAllocator(t, time.Now)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	c := newContext(t, a, app, "user-1")
	s := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, false))

	key, err := a.CreateApplicationKey(t.Context(), keyFor(app, "lv", "browser:live-view"))
	if err != nil {
		t.Fatalf("CreateApplicationKey: %v", err)
	}

	mint := NewBrowserLiveView{SessionID: s.ID, ApplicationID: app.ID, KeyID: key.ID, Mode: browser.ViewInput,
		Hash: hashOf("context-view"), TTL: browser.DefaultViewTTL}

	if _, err := a.MintBrowserLiveView(t.Context(), mint); !errors.Is(err, ErrBrowserLiveViewOfContext) {
		t.Errorf("a view of a context's session without browser:contexts = %v, want ErrBrowserLiveViewOfContext", err)
	}

	mint.Contexts = true

	if _, err := a.MintBrowserLiveView(t.Context(), mint); err != nil {
		t.Errorf("a view of a context's session with browser:contexts = %v, want it minted", err)
	}
}

// A WRITER'S ANSWER IS ITS OWN APPLICATION'S: asked by another application, its context is
// one that does not exist, never one that is held.
func TestAWritersAnswerIsItsApplicationsAlone(t *testing.T) {
	a, epoch := newContextAllocator(t, time.Now)
	g := publishedBrowserGolden(t, a, epoch)
	app, other := newApp(t, a), newApp2(t, a)
	c := newContext(t, a, app, "user-1")

	runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))

	if err := a.ContextWriterAdmits(t.Context(), app.ID, c.ID, time.Minute); !errors.Is(err, ErrContextLocked) {
		t.Errorf("the application's own persisting start beside its writer = %v, want ErrContextLocked", err)
	}

	if err := a.ContextWriterAdmits(t.Context(), other.ID, c.ID, time.Minute); !errors.Is(err,
		ErrBrowserContextNotFound) {
		t.Errorf("another application's persisting start = %v, want ErrBrowserContextNotFound", err)
	}
}

// A READY POINTER TO NO VERSION AT ALL is as wrong as one to another context's: a read is
// could-not-tell, and the context is still deleted, its key shredded.
func TestADanglingReadyPointerStillDeletes(t *testing.T) {
	a, _ := newContextAllocator(t, time.Now)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	withDataKey(t, a, ring, keyID, c.ID)

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "UPDATE browser_contexts SET ready_version = '"+
			strings.Repeat("d", 32)+"' WHERE id = '"+c.ID+"'")

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := a.BrowserContext(t.Context(), c.ID); err == nil || errors.Is(err, ErrBrowserContextNotFound) {
		t.Errorf("a context whose ready pointer names no version reads %v, want could-not-tell", err)
	}

	view, err := a.DeleteBrowserContextOf(t.Context(), app.ID, c.ID, "application")
	if err != nil || view.Ready != nil || view.Context.DeletedAt.IsZero() {
		t.Errorf("the deletion of a context whose ready pointer names no version = %+v, %v; want it deleted", view,
			err)
	}

	if _, err := a.ExistingDataKey(t.Context(), contextsDomain, c.ID); !errors.Is(err, ErrNoDataKey) {
		t.Errorf("the deleted context's data key reads %v, want it shredded", err)
	}

	if _, err := a.BrowserContext(t.Context(), c.ID); !errors.Is(err, ErrBrowserContextNotFound) {
		t.Errorf("the deleted context reads %v, want ErrBrowserContextNotFound", err)
	}
}

// A SAVE IN FLIGHT WHEN ITS CONTEXT IS DELETED FAILS FOR THAT, and the session says the
// same: one reason on both records, never the compute's on one and the deletion's on the
// other.
func TestASaveLostToItsContextsDeletionSaysSoOnBoth(t *testing.T) {
	a, epoch := newContextAllocator(t, time.Now)
	g := publishedBrowserGolden(t, a, epoch)
	app := newApp(t, a)
	ring, _, keyID := keyed(t, a)
	c := newContext(t, a, app, "user-1")
	dk := withDataKey(t, a, ring, keyID, c.ID)

	s := runningContextSession(t, a, contextSessionRequest(t, a, app, g, c.ID, true))
	v := savedVersion(t, a, s, dk.ID)

	if _, err := a.RemoveApplication(t.Context(), app.ID, "operator ops"); err != nil {
		t.Fatalf("RemoveApplication: %v", err)
	}

	endedSession(t, a, s)

	got, err := a.BrowserContextVersion(t.Context(), v.ID)
	if err != nil || got.State != browser.VersionFailed || got.Reason != saveLostWithContext {
		t.Errorf("the save in flight reads %+v, %v; want failed for its context's deletion", got, err)
	}

	if ended := sessionOf(t, a, s.ID); ended.Detail != browser.SaveLostDetail+saveLostWithContext {
		t.Errorf("the session reads %q, want its save lost to its context's deletion", ended.Detail)
	}
}

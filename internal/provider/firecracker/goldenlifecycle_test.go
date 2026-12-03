package firecracker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guesthold"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/provider"
)

// A GOLDEN BUILD IS TOLD ONLY TO HOLD, AND IS GIVEN THE DEVICE ITS HOLD IS ASKED OVER:
// no registration, no command, no cache key, and a vsock beside its drives.
func TestAGoldenBuildIsToldOnlyToHold(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launchGolden(t)

	md, err := metadata(aGoldenBuild())
	if err != nil {
		t.Fatal(err)
	}

	latest, ok := md["latest"].(map[string]any)
	if !ok {
		t.Fatalf("a golden build's metadata has no latest: %v", md)
	}

	data, ok := latest["meta-data"].(map[string]any)
	if !ok {
		t.Fatalf("a golden build's metadata has no meta-data: %v", latest)
	}

	billet, ok := data["billet"].(map[string]any)
	if !ok {
		t.Fatalf("a golden build's metadata has no billet: %v", data)
	}

	want := map[string]any{"contract": GuestContract, "runner-name": theInstance, "hold-for-capture": "1"}
	if len(billet) != len(want) {
		t.Errorf("a golden build's metadata is %v, want only %v", billet, want)
	}

	for k, v := range want {
		if billet[k] != v {
			t.Errorf("a golden build's metadata has %s = %v, want %v", k, billet[k], v)
		}
	}

	if body, ok := vmm.bodyPut("/vsock"); !ok || body["uds_path"] != "/"+guestVsockSocket {
		t.Errorf("a golden build's vsock was configured %v (%t), want its jail's own", body, ok)
	}

	// EVERY CACHE SLOT, empty, which a fork's caches attach through after it runs.
	for slot := range provider.MaxVolumes {
		id := provider.VolumeSlotID(slot)
		if body, ok := vmm.bodyPut("/drives/" + id); !ok || body["path_on_host"] != "/"+id {
			t.Errorf("a golden build's drive %s was configured %v (%t), want an empty slot", id, body, ok)
		}
	}

	shape, err := shapeOf(h.p.jailFor(theInstance))
	if err != nil || !shape.GoldenBuild {
		t.Errorf("a golden build's shape record is %+v (%v), want it to say golden build", shape, err)
	}
}

// ONLY A GOLDEN BUILD IS CAPTURED: a job's microVM is refused before it is paused,
// with nothing flushed or published, and so is a golden build whose guest never
// reaches its hold.
func TestACaptureTakesOnlyAGoldenBuildAtItsHold(t *testing.T) {
	t.Parallel()

	t.Run("a job's microVM", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		_, vmm := h.launch(t)

		_, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
		if err == nil || !strings.Contains(err.Error(), "not launched as a golden build") {
			t.Fatalf("Capture of a job = %v, want it refused", err)
		}

		assertCapturedNothing(t, h, vmm)

		if events := h.hold.events(); len(events) != 0 {
			t.Errorf("a refused capture asked the guest's hold: %v", events)
		}
	})

	t.Run("a guest that never holds", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		_, vmm := h.launchGolden(t)
		h.hold.mu.Lock()
		h.hold.silent = true
		h.hold.mu.Unlock()
		h.p.holdBound = 300 * time.Millisecond

		_, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
		if !errors.Is(err, errNeverHeld) || !errors.Is(err, provider.ErrNoGuestListener) {
			t.Fatalf("Capture of a guest that never holds = %v, want errNeverHeld", err)
		}

		assertCapturedNothing(t, h, vmm)
	})
}

// assertCapturedNothing holds a refused capture to a guest still running, with nothing
// flushed, published or staged.
func assertCapturedNothing(t *testing.T, h *harness, vmm *fakeVMM) {
	t.Helper()

	if state := vmm.currentState(); state != stateRunning {
		t.Errorf("a refused capture left the guest %s, want it running", state)
	}

	h.mu.Lock()
	flushed := len(h.flushed)
	h.mu.Unlock()

	if published, _, _ := h.disk.goldenCalls(); len(published) != 0 || flushed != 0 {
		t.Errorf("a refused capture published %v and flushed %d devices", published, flushed)
	}

	if _, err := os.Lstat(filepath.Join(h.p.snapshotsDir(), "gold-1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused capture published gold-1: %v", err)
	}
}

// A GUEST THAT LEFT ITS HOLD BY THE TIME THE LEASE IS LOCKED IS NEVER PAUSED: the hold
// asked again under the lock is answered by nothing, and the capture fails with the guest
// running and nothing published.
func TestACaptureWhoseGuestLeftItsHoldUnderTheLockIsRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t, WithNodeName("ubuntu-01"))
	_, vmm := h.launchGolden(t)

	// THE FIRST ASK ANSWERED, AND NOTHING LISTENS AFTER IT.
	h.hold.mu.Lock()
	h.hold.beforeHeld = func(string) {
		h.hold.mu.Lock()
		h.hold.silent = true
		h.hold.mu.Unlock()
	}
	h.hold.mu.Unlock()

	_, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
	if err == nil || !strings.Contains(err.Error(), "no longer answers at its hold") {
		t.Fatalf("a capture whose guest left its hold = %v, want it refused for that", err)
	}

	if events := h.hold.events(); !slices.Equal(events, []string{"held " + theInstance}) {
		t.Errorf("the hold was asked %v, want it held once", events)
	}

	if vmm.currentState() != stateRunning {
		t.Errorf("the guest is %s, want it running, never paused", vmm.currentState())
	}

	if _, err := os.Lstat(filepath.Join(h.p.snapshotsDir(), "gold-1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused capture published gold-1: %v", err)
	}
}

// A CAPTURE ASKS THE HOLD BEFORE THE PAUSE, AND LABELS THE GOLDEN WITH WHO PUBLISHED
// IT: the deployment, the node, the snapshot, the scope and the builder.
func TestACaptureAsksTheHoldAndLabelsItsGolden(t *testing.T) {
	t.Parallel()

	h := newHarness(t, WithNodeName("ubuntu-01"))
	_, vmm := h.launchGolden(t)

	var (
		stateAtHeld string
		asked       int
		lockedAt    error
	)

	h.hold.mu.Lock()
	h.hold.beforeHeld = func(string) {
		asked++
		if asked > 1 {
			return
		}

		stateAtHeld = vmm.currentState()

		// NOTHING OF THE NODE'S IS HELD WHILE THE HOLD IS WAITED FOR: the whole
		// lifecycle gate, which a List takes and a lease's lock shares, is free.
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		unlock, err := h.p.lockLifecycle(ctx)
		if err == nil {
			unlock()
		}

		lockedAt = err
	}
	h.hold.mu.Unlock()

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err != nil {
		t.Fatalf("Capture: %v", err)
	}

	if lockedAt != nil {
		t.Errorf("the node's lifecycle was held while the capture waited for the hold: %v", lockedAt)
	}

	// ASKED BEFORE THE LEASE IS LOCKED, AND ONCE MORE UNDER IT; NEVER RELEASED.
	if events := h.hold.events(); !slices.Equal(events, []string{"held " + theInstance, "held " + theInstance}) {
		t.Errorf("the capture asked the hold %v, want it asked twice and not released", events)
	}

	// THE HOLD CAME FIRST: the guest was running when it answered, and is paused now.
	if stateAtHeld != stateRunning || vmm.currentState() != statePaused {
		t.Errorf("the guest was %s when its hold answered and is %s now, want running and then paused",
			stateAtHeld, vmm.currentState())
	}

	h.disk.mu.Lock()
	meta := h.disk.publishedMeta
	h.disk.mu.Unlock()

	want := map[string]string{
		"deployment": testDeployment, "node": "ubuntu-01", "snapshot": "gold-1", "scope": theScope,
		"builder": theLease,
	}
	if len(meta) != 1 || len(meta[0]) != len(want) {
		t.Fatalf("the capture labelled its golden %v, want %v", meta, want)
	}

	for k, v := range want {
		if meta[0][k] != v {
			t.Errorf("the golden's %s is %q, want %q", k, meta[0][k], v)
		}
	}
}

// A FORK IS RELEASED FROM ITS HOLD ONLY ONCE IT RUNS WITH ITS OWN METADATA, over the
// vsock its jail names: a fork released earlier would read an empty document.
func TestAForkIsReleasedOnlyOnceItRunsWithItsOwnMetadata(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	var vmm *fakeVMM

	h.mu.Lock()
	h.onJailer = func(id string) { vmm = h.serveVMM(t, id) }
	h.mu.Unlock()

	var atRelease []string

	var stateAtRelease string

	h.hold.mu.Lock()
	h.hold.beforeRelease = func(string) {
		atRelease = vmm.calls()
		stateAtRelease = vmm.currentState()
	}
	h.hold.mu.Unlock()

	if _, err := h.p.Restore(t.Context(), aRestoreSpec(), "gold-1", h.theEvidence(t)); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	// PROVED UNIQUE, THEN RELEASED ONCE (#938): the proof leaves the guest held, and the
	// release is a connection of its own.
	if events := h.hold.events(); !slices.Equal(events, []string{"held " + theInstance, "unique " + theInstance,
		"held " + theInstance, "released " + theInstance}) {
		t.Fatalf("the restore asked the hold %v, want the fork proved unique and then released once", events)
	}

	if stateAtRelease != stateRunning || !slices.ContainsFunc(atRelease, func(c string) bool {
		return strings.HasPrefix(c, "PUT /mmds")
	}) {
		t.Errorf("the fork was released %s, after %v: want it running with its metadata placed",
			stateAtRelease, atRelease)
	}

	body, ok := vmm.bodyPut("/snapshot/load")
	if !ok {
		t.Fatal("the snapshot was never loaded")
	}

	if override, ok := body["vsock_override"].(map[string]any); !ok || override["uds_path"] != "/"+guestVsockSocket {
		t.Errorf("the load named the vsock %v, want the jail's own", body["vsock_override"])
	}

	shape, err := shapeOf(h.p.jailFor(theInstance))
	if err != nil || shape.RestoredFrom == nil || *shape.RestoredFrom != (restoredFrom{Snapshot: "gold-1",
		Builder: theBuilder}) {
		t.Errorf("the fork's shape record is %+v (%v), want it to name the golden it came from", shape, err)
	}
}

// A FORK WHOSE "released" IS LOST IS STILL RELEASED: asked again, it answers
// "released", and unwinding it would destroy a runner that may already have registered.
func TestAForkWhoseAnswerIsLostIsStillReleased(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)
	h.hold.mu.Lock()
	h.hold.loseReleased = true
	h.hold.mu.Unlock()

	inst, _, err := h.restoreWith(t, "gold-1")
	if err != nil || inst == nil || !inst.Running {
		t.Fatalf("Restore of a fork whose answer was lost = %v, %v, want it running", inst, err)
	}

	if _, err := os.Lstat(h.p.jailFor(theInstance).dir()); err != nil {
		t.Errorf("the released fork's jail is gone: %v", err)
	}
}

// A FORK WHOSE RELEASE IS NEVER RECEIVED IS UNWOUND, though "release" was written: a
// guest that then stops listening proves nothing, and only a "released" is a release.
func TestAForkWhoseReleaseIsNeverReceivedIsUnwound(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)
	h.hold.mu.Lock()
	h.hold.vanishOnRelease = true
	h.hold.mu.Unlock()
	h.p.releaseBound = 300 * time.Millisecond

	if _, _, err := h.restoreWith(t, "gold-1"); err == nil || !strings.Contains(err.Error(), "not released") {
		t.Fatalf("Restore of a fork that never received its release = %v, want it unwound", err)
	}

	// THE RELEASE WAS WRITTEN WHOLE AND READ, so the unwind comes from no answer, not
	// from a write that failed.
	if !slices.Contains(h.hold.events(), "release unanswered "+theInstance) {
		t.Errorf("the guest was asked %v, want the release written and read", h.hold.events())
	}

	if _, err := os.Lstat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an unreleased fork's jail is still there: %v", err)
	}
}

// A RELEASE IS ASKED ON A CONTEXT OF ITS OWN: a caller whose context ends while the
// fork's answer is lost does not unwind a fork that was released, which says so when
// it is asked again.
func TestAReleaseOutlivesItsCallersContext(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	h.hold.mu.Lock()
	h.hold.loseReleased = true
	h.hold.beforeRelease = func(string) { cancel() }
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	if _, err := h.p.Restore(ctx, aRestoreSpec(), "gold-1", h.theEvidence(t)); err != nil {
		t.Fatalf("Restore whose caller gave up after the release = %v, want the fork kept", err)
	}

	if events := h.hold.events(); !slices.Contains(events, "released again "+theInstance) {
		t.Errorf("the guest was asked %v, want it asked again after the lost answer", events)
	}
}

// A FORK'S CACHE SLOTS ARE THERE BEFORE ITS VMM OPENS THEM, and its caches attach after
// it runs: a restore names no volume before boot.
func TestAForksCacheSlotsAreItsGoldens(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	if _, _, err := h.restoreWith(t, "gold-1"); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	for slot := range provider.MaxVolumes {
		if _, err := os.Lstat(h.p.jailFor(theInstance).volumePath(slot)); err != nil {
			t.Errorf("the fork's cache slot %d is not there: %v", slot, err)
		}
	}

	other := newHarness(t)
	publish(t, other, "gold-1", 0o444)

	spec := aRestoreSpec()
	spec.Volumes = []provider.VolumeMount{{Device: "/dev/rbd3"}}

	if _, err := other.p.Restore(t.Context(), spec, "gold-1", other.theEvidence(t)); err == nil ||
		!strings.Contains(err.Error(), "before boot") {
		t.Errorf("Restore naming a volume before boot = %v, want it refused", err)
	}
}

// A SHARE CARRIES THE GOLDEN IT PROVED, though the name is published again before it
// reads: what it reads is the descriptors it opened.
func TestAShareCarriesTheGoldenItProvedThoughTheNameChanges(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	dir := publish(t, h, "gold-1", 0o444)
	want := h.theEvidence(t)

	h.disk.mu.Lock()
	h.disk.onShare = func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}

		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Error(err)
		}

		for _, file := range []string{snapshotStateFile, snapshotMemoryFile} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte("another golden's "+file), 0o444); err != nil {
				t.Error(err)
			}
		}
	}
	h.disk.mu.Unlock()

	if err := h.p.ShareGolden(t.Context(), "gold-1", want); err != nil {
		t.Fatalf("ShareGolden: %v", err)
	}

	h.disk.mu.Lock()
	share := h.disk.shares[theBuilder]
	h.disk.mu.Unlock()

	if string(share.memory) != "captured "+snapshotMemoryFile || string(share.state) != "captured "+snapshotStateFile {
		t.Errorf("the share carried %q and %q, want the golden it proved", share.state, share.memory)
	}
}

// A FETCH THE STORE COULD NOT COMPLETE IS NOT A REFUSAL OF THE GOLDEN: a timeout or a
// share removed mid-copy says nothing about whether it is the one the evidence names.
func TestAFetchTheStoreCouldNotCompleteIsNoRefusal(t *testing.T) {
	t.Parallel()

	from, to := newHarness(t), newHarness(t)
	want := sharedFrom(t, from, to)

	to.disk.mu.Lock()
	to.disk.fetchErr = context.DeadlineExceeded
	to.disk.mu.Unlock()

	err := to.p.FetchGolden(t.Context(), "gold-9", want)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, provider.ErrGoldenNotExpected) {
		t.Fatalf("FetchGolden whose store timed out = %v, want the timeout and no refusal", err)
	}

	assertNoStaging(t, to)
}

// A FETCH SWEEPS WHAT A KILLED FETCH LEFT BEFORE IT TAKES ROOM OF ITS OWN, so a node
// that only fetches never fills with them, even when this fetch fails.
func TestAFetchSweepsWhatAKilledFetchLeftFirst(t *testing.T) {
	t.Parallel()

	from, to := newHarness(t), newHarness(t)
	want := sharedFrom(t, from, to)

	if err := os.MkdirAll(to.p.snapshotsDir(), 0o755); err != nil {
		t.Fatal(err)
	}

	leftover := filepath.Join(to.p.snapshotsDir(), stagingPrefix+"killed")
	if err := os.Mkdir(leftover, 0o700); err != nil {
		t.Fatal(err)
	}

	to.disk.mu.Lock()
	to.disk.fetchErr = errors.New("no space left on device")
	to.disk.mu.Unlock()

	if err := to.p.FetchGolden(t.Context(), "gold-9", want); err == nil {
		t.Fatal("FetchGolden whose copy failed succeeded")
	}

	if _, err := os.Lstat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the fetch left what a killed fetch staged: %v", err)
	}
}

// A NODE THAT ONLY FETCHES AND REMOVES STILL SWEEPS what a killed fetch left.
func TestARemovalSweepsWhatAKilledFetchLeft(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	leftover := filepath.Join(h.p.snapshotsDir(), stagingPrefix+"killed")
	if err := os.Mkdir(leftover, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := h.p.RemoveGolden(t.Context(), "gold-1", h.theEvidence(t)); err != nil {
		t.Fatalf("RemoveGolden: %v", err)
	}

	if _, err := os.Lstat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the removal left what a killed fetch staged: %v", err)
	}
}

// A FORK THAT CANNOT BE MADE UNIQUE IS NEVER RELEASED, and its refusal is final: the
// node stops asking at once rather than at its bound, and unwinds the fork (#938).
func TestAForkThatCannotBeMadeUniqueIsNeverReleased(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)
	h.hold.mu.Lock()
	h.hold.notUnique = guesthold.RefusedReseed
	h.hold.mu.Unlock()
	h.p.proveBound = time.Minute

	_, _, err := h.restoreWith(t, "gold-1")
	if !errors.Is(err, errNeverUnique) || !errors.Is(err, guesthold.ErrNotUnique) {
		t.Fatalf("Restore of a fork that cannot be made unique = %v, want it refused as not unique", err)
	}

	asked := 0

	for _, event := range h.hold.events() {
		if strings.HasPrefix(event, "unique ") {
			asked++
		}
	}

	if asked != 1 {
		t.Errorf("a final refusal was asked for %d times, want once: %v", asked, h.hold.events())
	}

	for _, event := range h.hold.events() {
		if strings.HasPrefix(event, "released") || strings.HasPrefix(event, "release ") {
			t.Errorf("a fork that is not unique was asked to release: %v", h.hold.events())
		}
	}

	if _, err := os.Lstat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a fork that is not unique left its jail: %v", err)
	}
}

// A FORK WHOSE RESTORE WAS ABANDONED WHILE IT PROVED ITSELF IS NEVER RELEASED: the
// proof that arrives after its caller gave up releases nothing, and the fork is
// unwound.
func TestAForkWhoseRestoreWasAbandonedIsNeverReleased(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	h.hold.mu.Lock()
	h.hold.whileProving = func(string) { cancel() }
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	if _, err := h.p.Restore(ctx, aRestoreSpec(), "gold-1", h.theEvidence(t)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Restore abandoned while it proved its fork = %v, want the caller's cancellation", err)
	}

	for _, event := range h.hold.events() {
		if strings.HasPrefix(event, "released") || strings.HasPrefix(event, "release ") {
			t.Errorf("a fork whose restore was abandoned was asked to release: %v", h.hold.events())
		}
	}

	if _, err := os.Lstat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a fork whose restore was abandoned left its jail: %v", err)
	}
}

// A PROOF THE NODE STOPPED WAITING FOR IS NOT WAITED FOR: a context that ends closes
// the exchange, so a fork whose restore was abandoned while it said nothing is unwound
// at once rather than when its exchange's own bound runs out.
func TestAnAbandonedProofIsNotWaitedFor(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	h.hold.mu.Lock()
	h.hold.whileProving = func(string) { cancel() }
	h.hold.silentUntilClosed = true
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	began := time.Now()

	if _, err := h.p.Restore(ctx, aRestoreSpec(), "gold-1", h.theEvidence(t)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Restore abandoned while its fork said nothing = %v, want the caller's cancellation", err)
	}

	// A FAILURE GUARD, not the condition: the exchange's own bound is minutes.
	if took := time.Since(began); took > 30*time.Second {
		t.Errorf("an abandoned proof was waited for %s", took)
	}

	// THE GUEST RECORDS ITS END after the node's: waited for, under a failure guard.
	for deadline := time.Now().Add(10 * time.Second); !slices.Contains(h.hold.events(), "unique cut "+theInstance); {
		if time.Now().After(deadline) {
			t.Fatalf("the guest's proof was never cut off: %v", h.hold.events())
		}

		time.Sleep(10 * time.Millisecond)
	}

	for _, event := range h.hold.events() {
		if strings.HasPrefix(event, "released") || strings.HasPrefix(event, "release ") {
			t.Errorf("a fork whose restore was abandoned was asked to release: %v", h.hold.events())
		}
	}
}

// A RELEASE WHOSE CALLER GAVE UP BEFORE ITS WRITE IS NEVER WRITTEN: a fork proved,
// whose restore is abandoned while its release waits on the guest's greeting, is asked
// for no release and is unwound.
func TestAReleaseAbandonedBeforeItsWriteIsNeverWritten(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// THE RELEASE'S GREETING, the first held after the fork proved itself: the caller
	// gives up then, and the greeting stalls until the test is done, so only a release
	// that ends with its caller returns.
	var gaveUp atomic.Bool

	stalled := make(chan struct{})
	t.Cleanup(func() { close(stalled) })

	h.hold.mu.Lock()
	h.hold.beforeHeld = func(instance string) {
		h.hold.mu.Lock()
		proved := h.hold.proved[instance]
		h.hold.mu.Unlock()

		if proved {
			gaveUp.Store(true)
			cancel()
			<-stalled
		}
	}
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	if _, err := h.p.Restore(ctx, aRestoreSpec(), "gold-1", h.theEvidence(t)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Restore abandoned at its release's greeting = %v, want the caller's cancellation", err)
	}

	if !gaveUp.Load() {
		t.Fatal("the caller never gave up at the release's greeting: the restore ended before it")
	}

	for _, event := range h.hold.events() {
		if strings.HasPrefix(event, "released") || strings.HasPrefix(event, "release ") {
			t.Errorf("a release abandoned before its write was written: %v", h.hold.events())
		}
	}

	if _, err := os.Lstat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a fork whose release was abandoned left its jail: %v", err)
	}
}

// A RELEASE WRITTEN WHOLE IS CONFIRMED HOWEVER ITS CALLER ENDS: the guest may have it,
// so a caller that gives up then, and an answer lost with it, leave the node asking
// again until the guest says it was released, never unwinding a fork that may run a
// lease.
func TestAReleaseWrittenWholeIsConfirmedAfterItsCallerGaveUp(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// THE GUEST HAS THE RELEASE; the caller gives up then, and the guest's answer is lost.
	// Its answer to the next connection comes after the node is reading, so a confirmation
	// the caller's ending cut short would never hear it.
	h.hold.mu.Lock()
	h.hold.loseReleased = true
	h.hold.slowReleasedAgain = 200 * time.Millisecond
	h.hold.beforeRelease = func(string) { cancel() }
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	if _, err := h.p.Restore(ctx, aRestoreSpec(), "gold-1", h.theEvidence(t)); err != nil {
		t.Fatalf("Restore whose release was written whole before its caller gave up = %v, want it confirmed", err)
	}

	if !slices.Contains(h.hold.events(), "released again "+theInstance) {
		t.Errorf("the release was never confirmed: %v", h.hold.events())
	}

	if _, err := os.Lstat(h.p.jailFor(theInstance).dir()); err != nil {
		t.Errorf("a fork that may run a lease was unwound: %v", err)
	}
}

// A RELEASE WRITTEN WHOLE IS HEARD ON ITS OWN CONNECTION after its caller gave up: the
// caller's ending stops at the write, so the guest's first answer is read rather than
// cut off and asked for again.
func TestAReleaseWrittenWholeIsHeardOnItsOwnConnection(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// THE CALLER GIVES UP AFTER THE GUEST HAS READ THE WHOLE RELEASE, before it answers.
	h.hold.mu.Lock()
	h.hold.slowReleased = 300 * time.Millisecond
	h.hold.beforeRelease = func(string) {
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
	}
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	if _, err := h.p.Restore(ctx, aRestoreSpec(), "gold-1", h.theEvidence(t)); err != nil {
		t.Fatalf("Restore whose caller gave up after its release was written = %v, want it confirmed", err)
	}

	if events := h.hold.events(); slices.Contains(events, "released again "+theInstance) {
		t.Errorf("the guest's first answer was cut off and asked for again: %v", events)
	}
}

// A FORK IS RECORDED RELEASED ONLY ON THE RECORD ITS CLAIM WROTE: one gone from under
// the restore is not written back as a release with nothing claimed in it.
func TestARecordGoneFromUnderARestoreIsNotWrittenBack(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	h.hold.mu.Lock()
	h.hold.whileProving = func(string) {
		if err := os.Remove(h.p.jailFor(theInstance).resourceFile()); err != nil {
			t.Error(err)
		}
	}
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	if _, err := h.p.Restore(t.Context(), aRestoreSpec(), "gold-1", h.theEvidence(t)); err == nil {
		t.Fatal("a restore whose record went from under it succeeded")
	}

	for _, e := range h.hold.events() {
		if strings.HasPrefix(e, "released ") {
			t.Errorf("a fork whose record went from under it was released: %v", h.hold.events())
		}
	}
}

// A RECORD THAT SAYS A FORK WAS RELEASED BEFORE ITS RESTORE RELEASED IT is not this
// restore's: its proof is not written into it, and the fork is never released.
func TestARecordReleasedBeforeTheRestoreIsNotItsOwn(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	h.hold.mu.Lock()
	h.hold.whileProving = func(string) {
		j := h.p.jailFor(theInstance)

		res, err := resourcesOf(j)
		if err != nil {
			t.Error(err)

			return
		}

		res.Released = true
		if err := h.p.writeResources(j, res); err != nil {
			t.Error(err)
		}
	}
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	if _, err := h.p.Restore(t.Context(), aRestoreSpec(), "gold-1", h.theEvidence(t)); err == nil {
		t.Fatal("a restore whose record already said released succeeded")
	}

	for _, e := range h.hold.events() {
		if strings.HasPrefix(e, "released ") {
			t.Errorf("a fork whose record already said released was released: %v", h.hold.events())
		}
	}
}

// A RELEASE WHOSE GUEST CANNOT BE REACHED ENDS WITH ITS CALLER: nothing was written, so
// a caller that gave up while every dial failed is a fork never released, and is not
// waited on for the release's own bound.
func TestAReleaseThatCannotReachItsGuestEndsWithItsCaller(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)
	h.p.releaseBound = time.Minute

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// PROVED, THEN UNREACHABLE: the release's dial never answers, and the caller gives up
	// while it waits.
	h.hold.mu.Lock()
	h.hold.whileProving = func(string) {
		h.hold.mu.Lock()
		h.hold.blockDials = func(string) { cancel() }
		h.hold.mu.Unlock()
	}
	h.hold.mu.Unlock()

	h.mu.Lock()
	h.onJailer = func(id string) { h.serveVMM(t, id) }
	h.mu.Unlock()

	began := time.Now()

	_, err := h.p.Restore(ctx, aRestoreSpec(), "gold-1", h.theEvidence(t))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Restore whose guest could not be reached when its caller gave up = %v, want the cancellation", err)
	}

	// A FAILURE GUARD, not the condition: the release's own bound is a minute.
	if took := time.Since(began); took > 20*time.Second {
		t.Errorf("a release abandoned while its guest was unreachable was waited on for %s", took)
	}
}

// A FORK'S PROOF IS RECORDED BEFORE ITS RELEASE, so a fork found released and running
// is one this node proved, and its record names the identity it proved.
func TestAForksProofIsRecordedBeforeItsRelease(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	var atRelease *uniqueRecord

	h.hold.mu.Lock()
	h.hold.beforeRelease = func(instance string) {
		if res, err := resourcesOf(h.p.jailFor(instance)); err == nil {
			atRelease = res.Unique
		}
	}
	h.hold.mu.Unlock()

	if _, _, err := h.restoreWith(t, "gold-1"); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	want := provedIdentity(theInstance)
	if atRelease == nil || *atRelease != (uniqueRecord{MachineID: want.MachineID, HostKeys: want.HostKeys,
		Hostname: want.Hostname, Docker: want.Docker, Barrier: guesthold.BarrierRevision}) {
		t.Errorf("at its release the fork's record held %+v, want the identity it proved %+v", atRelease, want)
	}

	h.hold.mu.Lock()
	hosts := slices.Clone(h.hold.hosts)
	h.hold.mu.Unlock()

	if len(hosts) != 1 || time.Since(hosts[0]) > time.Minute || time.Since(hosts[0]) < 0 {
		t.Errorf("the fork was given the node's time %v, want the time it was asked", hosts)
	}
}

// A FORK THAT IS NEVER RELEASED IS UNWOUND: it would run nothing, holding a jail, a
// clone and a tap.
func TestAForkThatIsNeverReleasedIsUnwound(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)
	h.hold.mu.Lock()
	h.hold.silent = true
	h.hold.mu.Unlock()
	h.p.proveBound, h.p.releaseBound = 300*time.Millisecond, 300*time.Millisecond

	// A GUEST THAT NEVER ANSWERS IS NEVER PROVED UNIQUE, so it is never released.
	_, _, err := h.restoreWith(t, "gold-1")
	if !errors.Is(err, errNeverUnique) {
		t.Fatalf("Restore of a fork that never answers = %v, want it refused as never proved unique", err)
	}

	if _, err := os.Lstat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an unreleased fork's jail is still there: %v", err)
	}
}

// A RESTORE TAKES TRUSTED WORK ONLY, and never a golden build, before anything is
// claimed: every fork shares its golden's identity until #938 makes it unique.
func TestARestoreTakesOnlyTrustedJobs(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(*provider.Spec){
		"untrusted work":    func(s *provider.Spec) { s.Trust = provider.TrustUntrusted },
		"unclassified work": func(s *provider.Spec) { s.Trust = provider.TrustUnknown },
		"a golden build": func(s *provider.Spec) {
			s.Workload, s.JITConfig, s.Command = provider.WorkloadGoldenBuild, "", nil
		},
	} {
		// AN UNTRUSTED BRIDGE, so a launch of untrusted work is one this node takes and
		// only the restore's own rule refuses it.
		h := newHarness(t, func(p *Provider) { p.cfg.UntrustedBridge = "br-untrusted" })
		publish(t, h, "gold-1", 0o444)

		spec := aRestoreSpec()
		edit(&spec)

		if _, err := h.p.Restore(t.Context(), spec, "gold-1", h.theEvidence(t)); err == nil ||
			!strings.Contains(err.Error(), "only trusted work") && !strings.Contains(err.Error(), "is a golden build") {
			t.Errorf("Restore of %s = %v, want the restore's own refusal", name, err)
		}

		if _, err := os.Lstat(h.p.jailFor(spec.Name).dir()); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a refused restore of %s claimed a jail: %v", name, err)
		}
	}
}

// A REMOVAL MAKES THE GOLDEN UNRESTORABLE, THEN UNLINKS IT, AND A FORK RUNNING FROM IT
// KEEPS ITS MEMORY: the jail's link is the inode.
func TestARemovedGoldenIsUnrestorableAndItsForksKeepTheirMemory(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	dir := publish(t, h, "gold-1", 0o444)
	want := h.theEvidence(t)

	if _, _, err := h.restoreWith(t, "gold-1"); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if err := h.p.RemoveGolden(t.Context(), "gold-1", want); err != nil {
		t.Fatalf("RemoveGolden: %v", err)
	}

	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the removed golden is still published: %v", err)
	}

	entries, err := os.ReadDir(h.p.snapshotsDir())
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), removingPrefix) {
			t.Errorf("the removal left %s behind", entry.Name())
		}
	}

	// THE FORK'S LINK IS THE INODE, which outlives the published name.
	if raw, err := os.ReadFile(filepath.Join(h.p.jailFor(theInstance).root(), snapshotMemoryFile)); err != nil ||
		string(raw) != "captured "+snapshotMemoryFile {
		t.Errorf("the fork's memory reads %q (%v) after its golden was removed", raw, err)
	}

	other := aRestoreSpec()
	other.Name = provider.InstanceName("0000000000000000000000000000beef")

	if _, err := h.p.Restore(t.Context(), other, "gold-1", want); !errors.Is(err, provider.ErrGoldenAbsent) {
		t.Errorf("a restore of the removed golden = %v, want ErrGoldenAbsent", err)
	}

	// AND A GOLDEN ALREADY GONE IS ALREADY REMOVED.
	if err := h.p.RemoveGolden(t.Context(), "gold-1", want); err != nil {
		t.Errorf("RemoveGolden of a golden already gone = %v", err)
	}
}

// A REMOVAL TAKES ONLY THE GOLDEN ITS EVIDENCE NAMES: another under that name is left.
func TestARemovalTakesOnlyTheGoldenItsEvidenceNames(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	dir := publish(t, h, "gold-1", 0o444)
	want := h.theEvidence(t)
	want.Builder = "0000000000000000000000000000dead"

	if err := h.p.RemoveGolden(t.Context(), "gold-1", want); !errors.Is(err, provider.ErrGoldenNotExpected) {
		t.Fatalf("RemoveGolden with another golden's evidence = %v, want ErrGoldenNotExpected", err)
	}

	if _, err := os.Lstat(filepath.Join(dir, snapshotMemoryFile)); err != nil {
		t.Errorf("a refused removal took the golden: %v", err)
	}
}

// A REMOVAL A CRASH CUT SHORT IS SWEPT: the withdrawn directory goes with the staging
// at the next publication, under the same lock.
func TestARemovalACrashCutShortIsSwept(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	leftover := filepath.Join(h.p.snapshotsDir(), removingPrefix+"0123456789abcdef")
	if err := os.Rename(filepath.Join(h.p.snapshotsDir(), "gold-1"), leftover); err != nil {
		t.Fatal(err)
	}

	h.launchGolden(t)

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-2", theScope); err != nil {
		t.Fatalf("Capture: %v", err)
	}

	if _, err := os.Lstat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the withdrawn %s was not swept: %v", leftover, err)
	}
}

// WHAT A GOLDEN STILL HOLDS IS REPORTED: the forks a restore of it started here, and
// the clones of its disk in the store; never a fork of another golden.
func TestWhatAGoldenStillHoldsIsReported(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	h.disk.mu.Lock()
	h.disk.goldenList = []provider.GoldenDisk{
		{Builder: theBuilder, Children: []string{"billet-cache/" + theInstance}, Read: true},
		{Builder: "0000000000000000000000000000dead", Children: []string{"billet-cache/billet-other"}, Read: true},
		// ONE THE STORE COULD NOT READ.
		{Builder: "0000000000000000000000000000f00d", Disk: true},
	}
	h.disk.mu.Unlock()

	if _, _, err := h.restoreWith(t, "gold-1"); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	holds, err := h.p.GoldenHolds(t.Context(), theBuilder)
	if err != nil {
		t.Fatalf("GoldenHolds: %v", err)
	}

	if !slices.Equal(holds.Instances, []string{theInstance}) ||
		!slices.Equal(holds.Clones, []string{"billet-cache/" + theInstance}) {
		t.Errorf("GoldenHolds = %+v, want the fork and its clone", holds)
	}

	none, err := h.p.GoldenHolds(t.Context(), "0000000000000000000000000000beef")
	if err != nil || len(none.Instances) != 0 || len(none.Clones) != 0 {
		t.Errorf("GoldenHolds of a golden nothing restored = %+v, %v", none, err)
	}

	if _, err := h.p.GoldenHolds(t.Context(), "gold-1"); err == nil {
		t.Error("GoldenHolds accepted a name that is no builder's")
	}

	// A RECLAIMED GOLDEN, NO LONGER LISTED, IS ASKED OF THE TRASH: the forks still
	// reading it there are reported, from any node.
	h.disk.mu.Lock()
	h.disk.trashedClones = map[string][]string{"0000000000000000000000000000cafe": {"billet-cache/billet-far"}}
	// ITS SHARED FILES LEFT BEHIND, LISTED WITHOUT A DISK, do not hide the trash.
	h.disk.goldenList = append(h.disk.goldenList, provider.GoldenDisk{Builder: "0000000000000000000000000000cafe",
		Files: true, Read: true})
	h.disk.mu.Unlock()

	reclaimed, err := h.p.GoldenHolds(t.Context(), "0000000000000000000000000000cafe")
	if err != nil || !slices.Equal(reclaimed.Clones, []string{"billet-cache/billet-far"}) {
		t.Errorf("GoldenHolds of a reclaimed golden = %+v, %v, want the clone still reading it", reclaimed, err)
	}

	// A GOLDEN ITS STORE COULD NOT READ IS COULD-NOT-TELL, never "nothing reads it".
	if unread, err := h.p.GoldenHolds(t.Context(), "0000000000000000000000000000f00d"); err == nil {
		t.Errorf("GoldenHolds of a golden its store could not read = %+v, want an error", unread)
	}
}

// A NODE'S FINGERPRINT FOR AN IMAGE IS THE ONE A CAPTURE OF THAT IMAGE RECORDS here.
func TestANodesFingerprintIsTheOneItsCapturesRecord(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launchGolden(t)

	evidence, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	fingerprint, err := h.p.Fingerprint(t.Context(), aSpec().Image)
	if err != nil || fingerprint != evidence.Fingerprint {
		t.Errorf("Fingerprint = %q (%v), and the capture recorded %q", fingerprint, err, evidence.Fingerprint)
	}

	h.p.hostKernel = func() (string, error) { return "6.8.0 #2 SMP", nil }

	if other, err := h.p.Fingerprint(t.Context(), aSpec().Image); err != nil || other == evidence.Fingerprint {
		t.Errorf("a host whose kernel changed has fingerprint %q (%v), the capture's", other, err)
	}
}

// A SHARE CARRIES THE GOLDEN EXACTLY AS PUBLISHED, and only the golden its evidence
// names; a disk that keeps no golden's files refuses it.
func TestAShareCarriesTheGoldenAsPublished(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	dir := publish(t, h, "gold-1", 0o444)
	want := h.theEvidence(t)

	if err := h.p.ShareGolden(t.Context(), "gold-1", want); err != nil {
		t.Fatalf("ShareGolden: %v", err)
	}

	record, err := os.ReadFile(filepath.Join(dir, compatibilityFile))
	if err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	share := h.disk.shares[theBuilder]
	h.disk.mu.Unlock()

	if !bytes.Equal(share.record, record) || share.deployment != testDeployment ||
		string(share.state) != "captured "+snapshotStateFile || string(share.memory) != "captured "+snapshotMemoryFile {
		t.Errorf("the share carried %+v", share)
	}

	other := want
	other.Scope = "repository:acme/other"

	if err := h.p.ShareGolden(t.Context(), "gold-1", other); !errors.Is(err, provider.ErrGoldenNotExpected) {
		t.Errorf("ShareGolden with another golden's evidence = %v, want ErrGoldenNotExpected", err)
	}

	h.p.disk = plainDisk{h.disk}

	if err := h.p.ShareGolden(t.Context(), "gold-1", want); err == nil ||
		!strings.Contains(err.Error(), "keeps no golden's files") {
		t.Errorf("ShareGolden on a disk that keeps no golden's files = %v", err)
	}
}

// sharedFrom shares a golden published on one node's harness into the store of
// another's, as two nodes of one store would see it, and answers its evidence.
func sharedFrom(t *testing.T, from, to *harness) provider.SnapshotEvidence {
	t.Helper()

	publish(t, from, "gold-1", 0o444)
	want := from.theEvidence(t)

	if err := from.p.ShareGolden(t.Context(), "gold-1", want); err != nil {
		t.Fatalf("ShareGolden: %v", err)
	}

	from.disk.mu.Lock()
	share := from.disk.shares[theBuilder]
	from.disk.mu.Unlock()

	to.disk.mu.Lock()
	to.disk.shares = map[string]fakeShare{theBuilder: share}
	to.disk.mu.Unlock()

	return want
}

// A GOLDEN SHARED BY ANOTHER NODE IS FETCHED, DIGESTED ON ARRIVAL AND PUBLISHED AS A
// CAPTURE IS, and then restores as one captured here would.
func TestAGoldenSharedByAnotherNodeIsFetchedAndRestores(t *testing.T) {
	t.Parallel()

	from, to := newHarness(t), newHarness(t)
	want := sharedFrom(t, from, to)

	if err := to.p.FetchGolden(t.Context(), "gold-9", want); err != nil {
		t.Fatalf("FetchGolden: %v", err)
	}

	for _, file := range []string{snapshotStateFile, snapshotMemoryFile, compatibilityFile} {
		if err := checkPublished(filepath.Join(to.p.snapshotsDir(), "gold-9", file)); err != nil {
			t.Errorf("the fetched %s: %v", file, err)
		}
	}

	assertNoStaging(t, to)

	if _, _, err := to.restoreExpecting(t, "gold-9", want); err != nil {
		t.Errorf("a fetched golden would not restore: %v", err)
	}

	// AND AGAIN IS DONE: nothing is fetched twice.
	before := len(to.disk.calledStore())

	if err := to.p.FetchGolden(t.Context(), "gold-9", want); err != nil {
		t.Errorf("FetchGolden of a golden already here = %v", err)
	}

	if after := to.disk.calledStore(); len(after) != before {
		t.Errorf("a fetch of a golden already here asked the store %v", after[before:])
	}
}

// A FETCH IS BOUNDED BEFORE IT COPIES AND JUDGED AFTER: a share that is not the
// evidence's record, or of a host this one is not, is refused with nothing copied;
// bytes that are not the evidence's are refused with nothing published.
func TestAFetchRefusesAnythingButTheGoldenItsEvidenceNames(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// stage changes the share or the fetching host, and answers the evidence the
		// fetch is given.
		stage func(t *testing.T, to *harness, want provider.SnapshotEvidence) provider.SnapshotEvidence
		want  error
		// copied says whether the refusal comes after the files were copied.
		copied bool
	}{
		{"another record", func(_ *testing.T, _ *harness, want provider.SnapshotEvidence) provider.SnapshotEvidence {
			want.Record = digestOf("another record")

			return want
		}, provider.ErrGoldenNotExpected, false},
		{"another deployment's", func(_ *testing.T, _ *harness, want provider.SnapshotEvidence) provider.SnapshotEvidence {
			want.Deployment = otherTestDeployment

			return want
		}, provider.ErrGoldenNotExpected, false},
		{"a host this one is not", func(_ *testing.T, to *harness, want provider.SnapshotEvidence) provider.SnapshotEvidence {
			to.p.hostKernel = func() (string, error) { return "6.8.0 #2 SMP", nil }

			return want
		}, provider.ErrGoldenIncompatible, false},
		{"a golden of another count of drive slots", func(t *testing.T, to *harness, want provider.SnapshotEvidence) provider.SnapshotEvidence {
			t.Helper()

			to.disk.mu.Lock()
			defer to.disk.mu.Unlock()

			share := to.disk.shares[theBuilder]

			var record compatibility
			if err := json.Unmarshal(share.record, &record); err != nil {
				t.Fatal(err)
			}

			record.DriveSlots = provider.MaxVolumes + 1

			raw, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}

			share.record = raw
			to.disk.shares[theBuilder] = share
			want.Record = digestOf(string(raw))

			return want
		}, provider.ErrGoldenIncompatible, false},
		{"memory larger than its guest", func(_ *testing.T, to *harness, want provider.SnapshotEvidence) provider.SnapshotEvidence {
			to.disk.mu.Lock()
			share := to.disk.shares[theBuilder]
			share.memory = make([]byte, int(aRestoreSpec().Memory)+1)
			to.disk.shares[theBuilder] = share
			to.disk.mu.Unlock()

			return want
		}, provider.ErrGoldenNotExpected, false},
		{"memory of another size", func(_ *testing.T, to *harness, want provider.SnapshotEvidence) provider.SnapshotEvidence {
			to.disk.mu.Lock()
			share := to.disk.shares[theBuilder]
			share.memory = append(share.memory, "more"...)
			to.disk.shares[theBuilder] = share
			to.disk.mu.Unlock()

			return want
		}, provider.ErrGoldenNotExpected, true},
		{"other memory of the same size", func(_ *testing.T, to *harness, want provider.SnapshotEvidence) provider.SnapshotEvidence {
			to.disk.mu.Lock()
			share := to.disk.shares[theBuilder]
			share.memory = []byte(strings.Repeat("x", len(share.memory)))
			to.disk.shares[theBuilder] = share
			to.disk.mu.Unlock()

			return want
		}, provider.ErrGoldenNotExpected, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			from, to := newHarness(t), newHarness(t)
			want := tc.stage(t, to, sharedFrom(t, from, to))

			err := to.p.FetchGolden(t.Context(), "gold-9", want)
			if !errors.Is(err, tc.want) {
				t.Fatalf("FetchGolden = %v, want %v", err, tc.want)
			}

			if copied := slices.Contains(to.disk.calledStore(), "fetch "+theBuilder); copied != tc.copied {
				t.Errorf("the refused fetch copied the files: %t, want %t", copied, tc.copied)
			}

			if _, err := os.Lstat(filepath.Join(to.p.snapshotsDir(), "gold-9")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a refused fetch published gold-9: %v", err)
			}

			assertNoStaging(t, to)
		})
	}
}

// TWO FETCHES OF ONE GOLDEN AT ONCE BOTH SUCCEED, and leave it published once: each
// copies without the store's lock, and the second, finding it published once it takes
// the lock to publish, removes its own copy and is done.
func TestTwoFetchesOfOneGoldenBothSucceedAndPublishItOnce(t *testing.T) {
	t.Parallel()

	from, to := newHarness(t), newHarness(t)
	want := sharedFrom(t, from, to)

	// BOTH READ THE SHARE BEFORE EITHER TAKES THE LOCK, so each found the golden
	// absent before the lock, and only the check under it can tell the second.
	var arrived sync.WaitGroup

	arrived.Add(2)

	to.disk.mu.Lock()
	to.disk.onShared = func() {
		arrived.Done()
		arrived.Wait()
	}
	to.disk.mu.Unlock()

	errs := make(chan error, 2)

	for range 2 {
		go func() { errs <- to.p.FetchGolden(t.Context(), "gold-9", want) }()
	}

	for range 2 {
		if err := <-errs; err != nil {
			t.Errorf("a fetch beside another of the same golden = %v", err)
		}
	}

	for _, file := range []string{snapshotStateFile, snapshotMemoryFile, compatibilityFile} {
		if err := checkPublished(filepath.Join(to.p.snapshotsDir(), "gold-9", file)); err != nil {
			t.Errorf("the fetched %s: %v", file, err)
		}
	}

	assertNoStaging(t, to)
}

// A FETCH NEVER REPLACES ANOTHER GOLDEN PUBLISHED UNDER ITS NAME.
func TestAFetchNeverReplacesAnotherGolden(t *testing.T) {
	t.Parallel()

	from, to := newHarness(t), newHarness(t)
	want := sharedFrom(t, from, to)

	dir := publish(t, to, "gold-9", 0o444)
	writeCompatibility(t, to, dir, func(c *compatibility) { c.Scope = "repository:acme/other" })

	if err := to.p.FetchGolden(t.Context(), "gold-9", want); err == nil ||
		!strings.Contains(err.Error(), "another golden is published") {
		t.Errorf("FetchGolden over another golden = %v, want it refused", err)
	}
}

// THE STORE'S GOLDENS ARE LISTED AND RECLAIMED AS THIS DEPLOYMENT'S, and a name that is
// no builder's is refused before the store is asked.
func TestTheStoresGoldensAreReclaimedAsThisDeployments(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if err := h.p.ReclaimGolden(t.Context(), theBuilder); err != nil {
		t.Fatalf("ReclaimGolden: %v", err)
	}

	if err := h.p.ReclaimGolden(t.Context(), "gold-1"); err == nil {
		t.Error("ReclaimGolden accepted a name that is no builder's")
	}

	if id, err := h.p.StoreID(t.Context()); err != nil || id != "ceph:fake/billet-cache" {
		t.Errorf("StoreID = %q, %v", id, err)
	}

	if _, err := h.p.GoldenDisks(t.Context()); err != nil {
		t.Errorf("GoldenDisks: %v", err)
	}

	want := []string{"reclaim " + testDeployment + " " + theBuilder, "id ", "list "}
	if got := h.disk.calledStore(); !slices.Equal(got, want) {
		t.Errorf("the store was asked %v, want %v", got, want)
	}

	// NOT WHILE THIS NODE STILL HOLDS THE BUILDER, whose jail is there until it is
	// destroyed: the store is not asked.
	held := newHarness(t)
	if err := os.MkdirAll(held.p.jailFor(provider.InstanceName(theBuilder)).dir(), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := held.p.ReclaimGolden(t.Context(), theBuilder); !errors.Is(err, provider.ErrGoldenInUse) {
		t.Errorf("ReclaimGolden while this node holds the builder = %v, want ErrGoldenInUse", err)
	}

	if got := held.disk.calledStore(); slices.Contains(got, "reclaim "+testDeployment+" "+theBuilder) {
		t.Errorf("the store was asked %v while this node holds the builder", got)
	}

	// NOR WHEN THE BUILDER'S JAIL IS UNDER ANOTHER FIRECRACKER BUILD'S DIRECTORY, as one
	// launched before an upgrade of the VMM is.
	upgraded := newHarness(t)
	old := jail{base: upgraded.p.cfg.ChrootBase, execName: "firecracker-v1.15.0", id: provider.InstanceName(theBuilder)}

	if err := os.MkdirAll(old.dir(), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := upgraded.p.ReclaimGolden(t.Context(), theBuilder); !errors.Is(err, provider.ErrGoldenInUse) {
		t.Errorf("ReclaimGolden while an older VMM's jail holds the builder = %v, want ErrGoldenInUse", err)
	}

	h.p.disk = plainDisk{h.disk}

	for name, call := range map[string]func() error{
		"ReclaimGolden": func() error { return h.p.ReclaimGolden(t.Context(), theBuilder) },
		"StoreID":       func() error { _, err := h.p.StoreID(t.Context()); return err },
		"GoldenDisks":   func() error { _, err := h.p.GoldenDisks(t.Context()); return err },
		"FetchGolden": func() error {
			return h.p.FetchGolden(t.Context(), "gold-1", h.theEvidence(t))
		},
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "keeps no golden's files") {
			t.Errorf("%s on a disk that keeps no golden's files = %v", name, err)
		}
	}
}

// A SNAPSHOT NAME OR A NODE NAME THE GOLDEN'S DISK COULD NOT CARRY IS REFUSED before
// any guest is paused: a snapshot's by Capture's first check, a node's by New.
func TestANameTheGoldensDiskCouldNotCarryIsRefused(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"-gold", "", ".gold", "a/b", " gold", "gold-\u00e9", strings.Repeat("g", 201)} {
		if err := checkSnapshotName(name); err == nil {
			t.Errorf("checkSnapshotName accepted %q", name)
		}
	}

	if err := checkSnapshotName("gold-1." + strings.Repeat("g", 190)); err != nil {
		t.Errorf("checkSnapshotName refused a plain name: %v", err)
	}

	for _, node := range []string{"ubuntu-\u00e9", "-ubuntu", "ubuntu\n01"} {
		if _, err := tryHarness(t, WithNodeName(node)); err == nil || !strings.Contains(err.Error(), "WithNodeName") {
			t.Errorf("New with the node name %q = %v, want it refused", node, err)
		}
	}
}

// A STAGING ANOTHER HOLDS IS NOT SWEPT: a fetch fills one without the publish lock,
// holding a lock on the directory itself, and a capture's sweep under the publish lock
// passes over it, while it takes one nobody holds.
func TestASweepPassesOverAStagingAnotherHolds(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if err := os.MkdirAll(h.p.snapshotsDir(), 0o755); err != nil {
		t.Fatal(err)
	}

	held := filepath.Join(h.p.snapshotsDir(), stagingPrefix+"held")
	left := filepath.Join(h.p.snapshotsDir(), stagingPrefix+"left")

	for _, dir := range []string{held, left} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	fd, err := os.Open(held)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()

	if err := unix.Flock(int(fd.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	h.launchGolden(t)

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err != nil {
		t.Fatalf("Capture: %v", err)
	}

	if _, err := os.Lstat(held); err != nil {
		t.Errorf("the sweep took a staging another holds: %v", err)
	}

	if _, err := os.Lstat(left); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the sweep left a staging nobody holds: %v", err)
	}
}

// A PUBLICATION THAT ANSWERS ITS GENERATION WITH AN ERROR IS WITHDRAWN: the golden's
// disk was published, and no snapshot will name it, so the builder's teardown must
// find its clone again.
func TestAPublicationAnsweredWithAnErrorIsWithdrawn(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launchGolden(t)

	h.disk.mu.Lock()
	h.disk.publishRefErr = errors.New("ceph: something after the rename failed")
	h.disk.mu.Unlock()

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err == nil {
		t.Fatal("Capture whose publication failed succeeded")
	}

	if _, withdrawn, _ := h.disk.goldenCalls(); len(withdrawn) != 1 {
		t.Errorf("the disk published with an error was withdrawn %d times, want once", len(withdrawn))
	}
}

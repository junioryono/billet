package firecracker

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

// A CAPTURE WHOSE SNAPSHOT LOST ITS ANSWER LEAVES NOTHING ITS BUILDER'S TEARDOWN CANNOT
// NAME (#1267).
//
// The generation is named and recorded in the jail before the disk is asked to create
// it. The cluster applies the snapshot and its answer is lost, so the capture answers an
// error. The builder's destroy then removes exactly that generation from the clone,
// before the discard, which would otherwise move a clone into the trash that the trash
// refuses to delete, and only then does the jail go.
func TestABuildersTeardownRemovesTheGenerationACaptureLostTheAnswerOf(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launchGolden(t)

	h.disk.mu.Lock()
	h.disk.snapshotLost = true
	h.disk.mu.Unlock()

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err == nil {
		t.Fatal("Capture succeeded though its snapshot's answer was lost")
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatalf("resourcesOf: %v", err)
	}

	want := theInstance + "@" + fakeGeneration

	if !slices.Equal(res.Captures, []string{fakeGeneration}) {
		t.Fatalf("the jail records the capture's generations as %v, want [%s]", res.Captures, fakeGeneration)
	}

	if s := h.disk.captureState(); !slices.Equal(s.snapshots, []string{want}) ||
		!slices.Equal(s.generations, []string{want}) {
		t.Fatalf("the disk holds %v after being asked for %v, want the lost snapshot %s", s.snapshots,
			s.generations, want)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	s := h.disk.captureState()

	if !slices.Equal(s.removed, []string{want}) {
		t.Errorf("the teardown removed %v, want exactly %s", s.removed, want)
	}

	if len(s.snapshots) != 0 || len(s.discardedHolding) != 0 {
		t.Errorf("the clone was discarded still carrying %v (left %v), which the trash refuses to delete",
			s.discardedHolding, s.snapshots)
	}

	if _, err := os.Stat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the builder's jail is still there after its teardown (%v)", err)
	}
}

// A GENERATION THAT WOULD NOT GO KEEPS THE BUILDER (#1267): its jail, which names it, and
// its clone, never moved to a trash that would refuse it, wait for a later Destroy.
func TestABuilderWhoseCaptureGenerationWouldNotGoIsKept(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launchGolden(t)

	h.disk.mu.Lock()
	h.disk.snapshotLost = true
	h.disk.removeGenerationErr = errors.New("rbd: (110) Connection timed out")
	h.disk.mu.Unlock()

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err == nil {
		t.Fatal("Capture succeeded though its snapshot's answer was lost")
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil ||
		!strings.Contains(err.Error(), "Connection timed out") {
		t.Fatalf("Destroy = %v, want the generation's removal refused", err)
	}

	h.disk.mu.Lock()
	discarded := slices.Clone(h.disk.discarded)
	h.disk.mu.Unlock()

	if slices.Contains(discarded, theInstance) {
		t.Error("the clone was discarded still carrying the capture's generation")
	}

	if _, err := os.Stat(h.p.jailFor(theInstance).dir()); err != nil {
		t.Fatalf("the builder's jail went though its generation stayed: %v", err)
	}

	// A LATER DESTROY THAT CAN REMOVE IT FINISHES.
	h.disk.mu.Lock()
	h.disk.removeGenerationErr = nil
	h.disk.mu.Unlock()

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy once the generation could go: %v", err)
	}

	if s := h.disk.captureState(); len(s.snapshots) != 0 || len(s.discardedHolding) != 0 {
		t.Errorf("the generation was left (%v), or the clone discarded holding it (%v)", s.snapshots,
			s.discardedHolding)
	}
}

// A CAPTURE TRIED AGAIN SETTLES EVERY GENERATION AN EARLIER ONE NAMED BEFORE NAMING ITS
// OWN, AND KEEPS THEM ALL IN ITS RECORD (#1267): a half-made snapshot is never carried into
// the golden its retry publishes, and the record still names the earlier one, so a create
// that lands after the retry's look (which the fake does not stage) is the teardown's to
// remove. (The fake's hold answers while its guest is paused, as a real one does not; this
// is the retry that reaches the capture's record.)
func TestACaptureTriedAgainSettlesTheGenerationsBeforeIt(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launchGolden(t)

	const first, second = "g20261202092212", "g20261202092310"

	h.disk.mu.Lock()
	h.disk.snapshotLost, h.disk.nextGeneration = true, first
	h.disk.mu.Unlock()

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err == nil {
		t.Fatal("Capture succeeded though its snapshot's answer was lost")
	}

	h.disk.mu.Lock()
	h.disk.snapshotLost, h.disk.nextGeneration = false, second
	h.disk.mu.Unlock()

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err != nil {
		t.Fatalf("Capture tried again: %v", err)
	}

	s := h.disk.captureState()

	if len(s.carried) != 0 {
		t.Errorf("the retry's golden carried %v from its clone", s.carried)
	}

	if !slices.Equal(s.removed, []string{theInstance + "@" + first}) {
		t.Errorf("the retry removed %v, want the first attempt's %s", s.removed, first)
	}

	if !slices.Equal(s.generations, []string{theInstance + "@" + first, theInstance + "@" + second}) {
		t.Errorf("the disk was asked for %v, want the first and then the second", s.generations)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || !slices.Equal(res.Captures, []string{first, second}) {
		t.Errorf("the jail records %v (%v), want both attempts' generations", res.Captures, err)
	}

	// AND THE TEARDOWN ASKS FOR EVERY ONE AGAIN, absent on the store's proof.
	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	s = h.disk.captureState()
	if !slices.Equal(s.removed, []string{theInstance + "@" + first, theInstance + "@" + first,
		theInstance + "@" + second}) {
		t.Errorf("the removals were %v, want the retry's, then the teardown's of both", s.removed)
	}
}

// A GENERATION THE CAPTURE FOUND ALREADY ON THE CLONE IS NOT ITS TO REMOVE (#1267): the
// record stops naming it, so the builder's teardown leaves the snapshot that was there.
func TestAGenerationAlreadyOnTheCloneIsLeftByTheTeardown(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launchGolden(t)

	h.disk.mu.Lock()
	h.disk.generationTaken = true
	h.disk.mu.Unlock()

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); !errors.Is(err, ErrGenerationTaken) {
		t.Fatalf("Capture = %v, want the generation found taken", err)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || len(res.Captures) != 0 {
		t.Fatalf("the jail records %v (%v), want no generation this capture did not create", res.Captures, err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if s := h.disk.captureState(); len(s.removed) != 0 {
		t.Errorf("the teardown removed %v, a snapshot the capture did not create", s.removed)
	}
}

// A GENERATION THAT CANNOT BE RECORDED IS NEVER CREATED, AND THE GUEST IS NEVER PAUSED
// (#1267): a snapshot nothing names is the leak this closes.
func TestACaptureWhoseGenerationCannotBeRecordedPausesNothing(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root writes into a directory whose mode refuses it")
	}

	h := newHarness(t)
	_, vmm := h.launchGolden(t)

	// A JAIL DIRECTORY NO RECORD CAN BE WRITTEN INTO.
	dir := h.p.jailFor(theInstance).dir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Errorf("give the jail directory its mode back: %v", err)
		}
	})

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err == nil ||
		!strings.Contains(err.Error(), "record the generation it creates") {
		t.Fatalf("Capture = %v, want the generation's record refused", err)
	}

	if s := h.disk.captureState(); len(s.generations) != 0 {
		t.Errorf("the disk was asked to create %v, which nothing records", s.generations)
	}

	if state := vmm.currentState(); state == statePaused {
		t.Error("a capture that could not record its generation paused the guest")
	}
}

// A RECORD THAT ONLY GROWS IS BOUNDED: past the most generations one build's captures may
// name, a capture is refused before it names another, and its guest is not paused.
func TestACaptureRefusesPastItsRecordsBound(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launchGolden(t)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	for range maxCaptureAttempts {
		res.Captures = append(res.Captures, fakeGeneration)
	}

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err == nil ||
		!strings.Contains(err.Error(), "the most one golden build's captures may") {
		t.Fatalf("Capture = %v, want it refused past the record's bound", err)
	}

	if s := h.disk.captureState(); len(s.generations) != 0 {
		t.Errorf("the disk was asked to create %v past the bound", s.generations)
	}

	if state := vmm.currentState(); state == statePaused {
		t.Error("a capture refused past its bound paused the guest")
	}
}

// A CAPTURE NAMES WHAT ITS GENERATION CARRIES, READ BEFORE THE PAUSE (#1230): the components
// billet installed into the generation the builder booted travel with its evidence, read for
// that exact generation; one it cannot read refuses the capture, and the guest is never paused.
func TestACaptureNamesWhatItsGenerationCarries(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launchGolden(t)

	h.disk.mu.Lock()
	h.disk.components = []string{"claude-code", "codex"}
	h.disk.mu.Unlock()

	ev, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	if ev.Components == nil || !slices.Equal(*ev.Components, []string{"claude-code", "codex"}) {
		t.Errorf("the capture's evidence names components %v, want claude-code and codex", ev.Components)
	}

	shape, err := shapeOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	asked := slices.Clone(h.disk.componentsAsked)
	h.disk.mu.Unlock()

	if len(asked) != 1 || asked[0] != shape.Image || shape.Image == "" {
		t.Errorf("the components asked were %v, want the generation the builder booted (%q)", asked, shape.Image)
	}

	// UNREADABLE: refused, nothing paused.
	h2 := newHarness(t)
	_, vmm := h2.launchGolden(t)

	h2.disk.mu.Lock()
	h2.disk.componentsErr = errors.New("ceph: rbd timed out")
	h2.disk.mu.Unlock()

	if _, err := h2.p.Capture(t.Context(), theInstance, "gold-1", theScope); err == nil ||
		!strings.Contains(err.Error(), "read what its generation carries") {
		t.Fatalf("a capture whose generation's components could not be read answered %v", err)
	}

	if state := vmm.currentState(); state == statePaused {
		t.Error("a capture that could not read what its generation carries paused the guest")
	}

	// A REF NAMING NO GENERATION BILLET PUBLISHED: captured, and none recorded, never refused.
	h3 := newHarness(t)
	h3.launchGolden(t)

	h3.disk.mu.Lock()
	h3.disk.componentsUnrecorded = true
	h3.disk.mu.Unlock()

	if ev, err := h3.p.Capture(t.Context(), theInstance, "gold-1", theScope); err != nil || ev.Components != nil {
		t.Errorf("a capture of a generation billet did not publish answered components %v (%v), want none "+
			"recorded", ev.Components, err)
	}
}

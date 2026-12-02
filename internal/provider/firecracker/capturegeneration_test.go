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

	if res.Capture != fakeGeneration {
		t.Fatalf("the jail records the capture's generation as %q, want %q", res.Capture, fakeGeneration)
	}

	if snapshots, generations, _, _ := h.disk.captureState(); !slices.Equal(snapshots, []string{want}) ||
		!slices.Equal(generations, []string{want}) {
		t.Fatalf("the disk holds %v after being asked for %v, want the lost snapshot %s", snapshots, generations,
			want)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	snapshots, _, removed, holding := h.disk.captureState()

	if !slices.Equal(removed, []string{want}) {
		t.Errorf("the teardown removed %v, want exactly %s", removed, want)
	}

	if len(snapshots) != 0 || len(holding) != 0 {
		t.Errorf("the clone was discarded still carrying %v (left %v), which the trash refuses to delete", holding,
			snapshots)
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

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("Destroy reported success though the capture's generation would not go")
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

	if snapshots, _, _, holding := h.disk.captureState(); len(snapshots) != 0 || len(holding) != 0 {
		t.Errorf("the generation was left (%v), or the clone discarded holding it (%v)", snapshots, holding)
	}
}

// A CAPTURE TRIED AGAIN SETTLES THE GENERATION THE FIRST RECORDED BEFORE NAMING ITS OWN
// (#1267), so a half-made snapshot is never carried into the golden its retry publishes.
func TestACaptureTriedAgainSettlesTheGenerationTheFirstLeft(t *testing.T) {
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

	snapshots, generations, removed, _ := h.disk.captureState()

	if !slices.Equal(removed, []string{theInstance + "@" + first}) {
		t.Errorf("the retry removed %v, want the first attempt's %s", removed, first)
	}

	if !slices.Equal(generations, []string{theInstance + "@" + first, theInstance + "@" + second}) {
		t.Errorf("the disk was asked for %v, want the first and then the second", generations)
	}

	if len(snapshots) != 0 {
		t.Errorf("the clone still carries %v into its golden", snapshots)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.Capture != second {
		t.Errorf("the jail records %q (%v), want the retry's generation %s", res.Capture, err, second)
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

	if _, generations, _, _ := h.disk.captureState(); len(generations) != 0 {
		t.Errorf("the disk was asked to create %v, which nothing records", generations)
	}

	if state := vmm.currentState(); state == statePaused {
		t.Error("a capture that could not record its generation paused the guest")
	}
}

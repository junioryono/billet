package firecracker

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// syncBuffer is a log buffer two goroutines may write.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

const endedFirstWarning = "had already ended before billet stopped it"

// endedFirstHarness launches a guest whose process seams are the recorded VMM, so
// no real process is ever signalled, and answers it with the provider's log.
func endedFirstHarness(t *testing.T, owner func(check int, dead bool) (bool, error)) (*harness, *recordedVMM,
	*syncBuffer,
) {
	t.Helper()

	var logs syncBuffer
	h := newHarness(t, WithLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	h.launch(t)

	return h, withRecordedVMM(h, owner), &logs
}

// A DESTROY THAT FINDS THE VMM ALREADY GONE SAYS THE GUEST ENDED FIRST, AND SENDS NO
// SIGNAL; ONE THAT STOPS A RUNNING GUEST, WHICH IS EVERY ORDINARY ONE, DOES NOT.
func TestADestroyFindingTheVMMGoneSaysTheGuestEndedFirst(t *testing.T) {
	t.Parallel()

	h, vmm, logs := endedFirstHarness(t, func(int, bool) (bool, error) { return false, nil })
	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if events, _ := vmm.state(); !strings.Contains(logs.String(), endedFirstWarning) ||
		strings.Contains(strings.Join(events, ","), "signal") {
		t.Errorf("a guest whose VMM had exited: signalled %v, logged:\n%s", events, logs.String())
	}

	h, vmm, logs = endedFirstHarness(t, func(_ int, dead bool) (bool, error) { return !dead, nil })
	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if events, _ := vmm.state(); strings.Contains(logs.String(), endedFirstWarning) ||
		!strings.Contains(strings.Join(events, ","), "signal killed") {
		t.Errorf("a running guest billet stopped: signalled %v, logged:\n%s", events, logs.String())
	}
}

// A DESTROY RETRIED AFTER BILLET'S OWN KILL NEVER COUNTS THE GUEST: the kill marks the
// jail first. The first destroy kills the VMM and fails on the root disk, keeping the
// jail; the retry finds the VMM gone, and billet's mark.
func TestADestroyRetriedAfterBilletsKillDoesNotCountIt(t *testing.T) {
	t.Parallel()

	h, _, logs := endedFirstHarness(t, func(_ int, dead bool) (bool, error) { return !dead, nil })
	h.disk.discardErr = errors.New("rbd: timed out")

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("a destroy whose root disk could not be discarded answered")
	}

	h.disk.discardErr = nil
	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the retried Destroy: %v", err)
	}

	if strings.Contains(logs.String(), endedFirstWarning) {
		t.Errorf("a destroy after billet's own kill counted the guest as ended first:\n%s", logs.String())
	}
}

// A GUEST THAT ENDED FIRST IS COUNTED ONCE: a retried destroy finds the mark the count
// left.
func TestAGuestThatEndedFirstIsCountedOnce(t *testing.T) {
	t.Parallel()

	h, _, logs := endedFirstHarness(t, func(int, bool) (bool, error) { return false, nil })
	h.disk.discardErr = errors.New("rbd: timed out")

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("a destroy whose root disk could not be discarded answered")
	}

	h.disk.discardErr = nil
	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the retried Destroy: %v", err)
	}

	if n := strings.Count(logs.String(), endedFirstWarning); n != 1 {
		t.Errorf("a guest that ended first was counted %d times:\n%s", n, logs.String())
	}
}

// A LAUNCH THAT FAILED IS NOT A GUEST THAT ENDED FIRST: its VMM died on start and the
// unwind could not discard its disk, keeping the jail, and the destroy that finishes it
// finds the VMM gone and billet's mark from the unwind.
func TestAFailedLaunchsLaterDestroyDoesNotCountIt(t *testing.T) {
	t.Parallel()

	var logs syncBuffer
	h := newHarness(t, WithLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	h.onJailer = func(id string) {
		vmm := h.serveVMM(t, id)
		vmm.dieOnStart = true
	}
	h.disk.discardErr = errors.New("rbd: timed out")

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil {
		t.Fatal("a launch whose VMM died on start answered")
	}

	// THE JAILER WROTE ITS PID FILE, as it does for a VMM that died on start, so only
	// the unwind's mark keeps this from reading as a guest that ran and ended.
	j := h.p.jailFor(theInstance)
	if err := os.MkdirAll(filepath.Dir(j.pidFile()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(j.pidFile(), []byte("4321\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	withRecordedVMM(h, func(int, bool) (bool, error) { return false, nil })
	h.disk.discardErr = nil

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if strings.Contains(logs.String(), endedFirstWarning) {
		t.Errorf("a failed launch's destroy counted its guest as ended first:\n%s", logs.String())
	}
}

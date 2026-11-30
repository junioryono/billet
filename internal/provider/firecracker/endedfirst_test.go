package firecracker

import (
	"bytes"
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

// destroyAfter launches a guest, writes its pid file, does what act does to its VMM,
// destroys it, and answers what the provider logged.
func destroyAfter(t *testing.T, owns bool, act func(vmm *fakeVMM)) string {
	t.Helper()

	var logs syncBuffer
	h := newHarness(t, WithLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
		withPidOwner(func(int, string) (bool, error) { return owns, nil }))

	_, vmm := h.launch(t)
	j := h.p.jailFor(theInstance)

	if err := os.MkdirAll(filepath.Dir(j.pidFile()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(j.pidFile(), []byte("4321\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	act(vmm)

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	return logs.String()
}

// A GUEST WHOSE VMM HAD EXITED BEFORE THE DESTROY IS SAID TO HAVE ENDED FIRST; ONE
// STILL RUNNING, WHICH IS EVERY ORDINARY GUEST, IS NOT.
func TestADestroyFindingTheVMMGoneSaysTheGuestEndedFirst(t *testing.T) {
	if got := destroyAfter(t, false, func(vmm *fakeVMM) { vmm.stop() }); !strings.Contains(got, endedFirstWarning) {
		t.Errorf("a guest whose VMM had exited was not said to have ended first:\n%s", got)
	}

	if got := destroyAfter(t, true, func(*fakeVMM) {}); strings.Contains(got, endedFirstWarning) {
		t.Errorf("a running guest billet stopped was said to have ended first:\n%s", got)
	}
}

// ONLY THE FIRST DESTROY ASKS: the marker is written before the kill, so a destroy
// retried after billet's own kill finds it and says nothing.
func TestEndedFirstIsAskedOncePerGuest(t *testing.T) {
	var logs syncBuffer
	h := newHarness(t, WithLogger(slog.New(slog.NewTextHandler(&logs, nil))),
		withPidOwner(func(int, string) (bool, error) { return false, nil }))

	_, vmm := h.launch(t)
	j := h.p.jailFor(theInstance)

	if err := os.MkdirAll(filepath.Dir(j.pidFile()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(j.pidFile(), []byte("4321\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// BILLET BEGAN TO STOP IT before: its marker is there, then the VMM exits.
	if err := os.WriteFile(filepath.Join(j.dir(), stoppingFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	vmm.stop()

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if strings.Contains(logs.String(), endedFirstWarning) {
		t.Errorf("a destroy after billet's own stop counted the guest as ended first:\n%s", logs.String())
	}
}

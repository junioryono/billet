package guestcheckout

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// THE MARKER'S LOCK HOLDS EVERY OTHER READER AND WRITER BACK (#1316): the agent's start does
// not read the marker, nor write it, while a settle holds the lock, and does once it lets go.
func TestTheMarkersLockHoldsTheAgentsStartBack(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "agent-settled")

	unlock, err := lockMarker(marker)
	if err != nil {
		t.Fatal(err)
	}

	read := make(chan error, 1)

	go func() {
		_, _, err := HoldStart(marker, time.Now)
		read <- err
	}()

	select {
	case err := <-read:
		unlock()
		t.Fatalf("the agent's start read the marker while its lock was held (%v)", err)
	case <-time.After(markerLockBound / 4):
	}

	unlock()

	select {
	case err := <-read:
		if err != nil {
			t.Fatalf("the agent's start, once the lock was let go: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the agent's start never read the marker once its lock was let go")
	}
}

// A LOCK HELD PAST ITS BOUND IS AN ERROR, never a wait without end: a caller refuses rather than
// hang on a holder that does not let go.
func TestAMarkerLockHeldPastItsBoundIsAnError(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "run", "billet", "agent-settled")

	unlock, err := lockMarker(marker)
	if err != nil {
		t.Fatalf("a lock whose directory did not exist: %v", err)
	}
	defer unlock()

	began := time.Now()

	if _, _, err := HoldStart(marker, time.Now); err == nil {
		t.Fatal("the agent's start read the marker while another held its lock")
	}

	if waited := time.Since(began); waited < markerLockBound || waited > markerLockBound+5*time.Second {
		t.Fatalf("the agent's start waited %s for the lock, want its bound, %s", waited, markerLockBound)
	}
}

// A MARKER IS JUDGED AT A TIME READ UNDER ITS LOCK, by the settle's start and its supervisor
// alike: never one read before a wait for the lock, by which the marker may have lapsed.
func TestAMarkerIsJudgedAtATimeReadUnderItsLock(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "agent-settled")
	if err := os.WriteFile(marker, []byte("4102444800 idle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	reads := 0
	locked := func() time.Time {
		reads++

		f, err := os.OpenFile(marker+".lock", os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()

		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
			t.Errorf("the time was read with the marker's lock not held (%v)", err)
		}

		return time.Now()
	}

	if _, err := MarkHeldStartOwed(marker, locked); err != nil {
		t.Fatal(err)
	}

	if _, _, err := HoldStart(marker, locked); err != nil {
		t.Fatal(err)
	}

	if reads != 2 {
		t.Errorf("the clock was read %d times, want once by each", reads)
	}
}

// A HELD MARKER IS MADE OWED, AND ONE A REFUSED REMOVAL HAS ALREADY TAKEN IS NEVER MADE AGAIN
// (#1391): it would hold that very start back.
func TestAMarkerIsMadeOwedOnlyWhileItHolds(t *testing.T) {
	t.Parallel()

	marker := filepath.Join(t.TempDir(), "agent-settled")
	now := func() time.Time { return time.Unix(1_800_000_000, 0) }

	if held, err := MarkHeldStartOwed(marker, now); err != nil || held {
		t.Errorf("an absent marker answered held %t (%v)", held, err)
	}

	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an absent marker was made: %v", err)
	}

	if err := os.WriteFile(marker, []byte("1800000060 idle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if held, err := MarkHeldStartOwed(marker, now); err != nil || !held {
		t.Errorf("a held marker answered held %t (%v)", held, err)
	}

	if raw, err := os.ReadFile(marker); err != nil || string(raw) != "1800000060 owed\n" {
		t.Errorf("a held marker is %q (%v), want its start owed under its deadline", raw, err)
	}

	// LAPSED, it is no settle's any more, and is left as it is.
	if err := os.WriteFile(marker, []byte("1799999990 idle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if held, err := MarkHeldStartOwed(marker, now); err != nil || held {
		t.Errorf("a lapsed marker answered held %t (%v)", held, err)
	}

	if raw, err := os.ReadFile(marker); err != nil || string(raw) != "1799999990 idle\n" {
		t.Errorf("a lapsed marker became %q (%v)", raw, err)
	}
}

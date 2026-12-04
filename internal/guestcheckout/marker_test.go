package guestcheckout

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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
		_, _, err := HoldStart(marker, time.Now, true)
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

	if _, _, err := HoldStart(marker, time.Now, true); err == nil {
		t.Fatal("the agent's start read the marker while another held its lock")
	}

	if waited := time.Since(began); waited < markerLockBound || waited > markerLockBound+5*time.Second {
		t.Fatalf("the agent's start waited %s for the lock, want its bound, %s", waited, markerLockBound)
	}
}

// A MARKER IS JUDGED AT A TIME READ UNDER ITS LOCK by the agent's start: never one read before a
// wait for the lock, by which the marker may have lapsed.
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

	if _, _, err := HoldStart(marker, locked, true); err != nil {
		t.Fatal(err)
	}

	if reads != 1 {
		t.Errorf("the clock was read %d times, want once", reads)
	}
}

// A START QUEUED AT BOOT THAT A SETTLE HOLDS BACK IS OWED; A RESTART IS NOT (#1463): its asker
// asks again once the settle lets go, and an idle settle's marker made owed would have a
// refused removal start an agent the settle never ended.
func TestOnlyAStartQueuedAtBootOwesTheSettle(t *testing.T) {
	t.Parallel()

	for name, owe := range map[string]bool{"a start queued at boot": true, "a restart": false} {
		marker := filepath.Join(t.TempDir(), "agent-settled")
		if err := os.WriteFile(marker, []byte("4102444800 idle\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, held, err := HoldStart(marker, time.Now, owe); err != nil || !held {
			t.Fatalf("%s under a settle that holds: held %t (%v)", name, held, err)
		}

		raw, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}

		if got := endedBefore(raw); got != owe {
			t.Errorf("%s left %q, whose start is owed %t, want %t", name, raw, got, owe)
		}
	}
}

// THE SUPERVISOR READS A SETTLE BY WHETHER IT HOLDS AND WHETHER IT ENDED AN AGENT (#1463): an
// end seen under an idle settle was no stop of the settle's.
func TestASettleIsReadByWhetherItEndedAnAgent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Now()

	for name, c := range map[string]struct {
		marker           string
		held, endedAgent bool
	}{
		"none":                  {},
		"one that ended it":     {marker: "4102444800\n", held: true, endedAgent: true},
		"an idle one":           {marker: "4102444800 idle\n", held: true},
		"one owed its start":    {marker: "4102444800 owed\n", held: true, endedAgent: true},
		"one past its deadline": {marker: "1\n"},
	} {
		marker := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		if c.marker != "" {
			if err := os.WriteFile(marker, []byte(c.marker), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		if held, endedAgent, err := SettleOf(marker, now); err != nil || held != c.held || endedAgent != c.endedAgent {
			t.Errorf("%s: held %t, ended an agent %t (%v), want %t and %t", name, held, endedAgent, err, c.held,
				c.endedAgent)
		}
	}

	unreadable := filepath.Join(dir, "a-directory")
	if err := os.MkdirAll(filepath.Join(unreadable, "inside"), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, _, err := SettleOf(unreadable, now); err == nil {
		t.Error("a marker that cannot be read was read")
	}
}

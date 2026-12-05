package guest

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// THIS PACKAGE'S TESTS READ AND HOLD THE SETTLE'S MARKER WITH NO CHILD PROCESS STARTED
// MEANWHILE: settleOf and holdStart are wrapped for the test binary in syscall.ForkLock's read
// lock, which every os/exec start holds for writing across its fork.
//
// A child copies every descriptor open when it is forked and keeps it until it execs, so a
// fork by a parallel test while the marker's lock is open would keep that flock held. The
// marker's lock waits for it within a bound of the clock it is given, and in a synctest bubble
// that bound passes in no real time at all while the bubble sleeps between polls: the
// supervisor's step then finds a settle it cannot read and judges nothing. With the lock held
// by another descriptor, TestAnAgentThatLeftAProcessRunningIsSeenToEnd's timeline reloaded
// nothing, its bubble having run 13.7 ms of real time (main's CI failed it, 2026-12-05).
//
// HELD FOR THE CALL ALONE, while the lock's descriptor is open, never a bubble's life: held for
// each bubble's life, as long as its records' fsyncs took, it held back the start of
// TestACommandTheStackRunsEndsAtItsBound past its 300 ms in race runs of the package on the
// shared Linux host, where main's did not.
func init() {
	settle, hold := settleOf, holdStart

	settleOf = func(path string, now time.Time) (bool, bool, error) {
		syscall.ForkLock.RLock()
		defer syscall.ForkLock.RUnlock()

		return settle(path, now)
	}

	holdStart = func(path string, now func() time.Time, owe bool) (time.Time, bool, error) {
		syscall.ForkLock.RLock()
		defer syscall.ForkLock.RUnlock()

		return hold(path, now, owe)
	}
}

// THE TEST BINARY'S READ OF THE MARKER WAITS FOR A FORK UNDER WAY: with the fork lock held for
// writing, as a start holds it until its child execs, a read begun meanwhile returns only once
// it is let go.
//
// NOT PARALLEL: the fork lock it holds for writing holds back every start of the binary.
func TestTheMarkerIsReadWithNoForkUnderWay(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "agent-settled")

	syscall.ForkLock.Lock()

	read := make(chan error, 1)

	go func() {
		_, _, err := settleOf(marker, time.Now())
		read <- err
	}()

	select {
	case err := <-read:
		syscall.ForkLock.Unlock()
		t.Fatalf("the marker was read while a fork was under way (%v)", err)
	case <-time.After(200 * time.Millisecond):
	}

	syscall.ForkLock.Unlock()

	select {
	case err := <-read:
		if err != nil {
			t.Fatalf("the marker could not be read once no fork was under way: %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the marker's read never returned once no fork was under way")
	}
}

// EVERY HOLD OF THE MARKER OF THIS PACKAGE'S IS THE SEAM'S: a call of guestcheckout's that
// takes the marker's lock anywhere else would be read with forks under way in its tests.
func TestEveryHoldOfTheMarkerIsTheSeams(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("this package's files were not found (%v)", err)
	}

	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}

		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}

		// A CALL, the name followed by its arguments: the seam's definition and its comment name
		// each without calling it.
		for _, call := range []string{"guestcheckout.SettleOf(", "guestcheckout.HoldStart(",
			"guestcheckout.MarkStartOwed("} {
			if strings.Contains(string(raw), call) {
				t.Errorf("%s takes the settle's marker through %s), not this package's seam", name, call)
			}
		}
	}

	// THE SEAM IS THERE, so a renamed one is not a guard that passes empty.
	raw, err := os.ReadFile("agentsupervise.go")
	if err != nil {
		t.Fatal(err)
	}

	for _, def := range []string{"settleOf  = guestcheckout.SettleOf\n", "holdStart = guestcheckout.HoldStart\n"} {
		if !strings.Contains(string(raw), def) {
			t.Errorf("agentsupervise.go does not define the seam %q", strings.TrimSpace(def))
		}
	}
}

// forkSafeWriteFile writes an executable a test is about to run.
//
// UNDER syscall.ForkLock, which every os/exec start holds while it creates its
// child: a fork by another parallel test while this file is open for writing
// inherits the descriptor, and exec of the file then fails with ETXTBSY ("text
// file busy") until that child execs (Go issue 22315). A shell that meets it on a
// shebang interpreter reports exit 126 and fails the test for nothing.
//
//nolint:unparam // the caller says the mode, as os.WriteFile's does; every one writes an executable today.
func forkSafeWriteFile(name string, data []byte, perm os.FileMode) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	return os.WriteFile(name, data, perm)
}

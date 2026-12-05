package guest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// noForks holds, from the start of the synctest bubble t is to its end, every child process
// from being started: the first call of every bubble of this package's.
//
// UNDER syscall.ForkLock's read lock, which os/exec's start holds for writing across its
// fork: a child copies every descriptor open when it is forked, and keeps it until it execs,
// so a fork by another parallel test while the bubble holds a settle marker's lock open would
// keep that flock held. The marker's lock waits for it within a bound of the bubble's clock,
// which passes in no real time at all while the bubble sleeps between its polls, so the
// bubble's step finds a settle it cannot read and judges nothing: with the lock held by
// another descriptor, TestAnAgentThatLeftAProcessRunningIsSeenToEnd's timeline reloaded
// nothing, its bubble ran 13.7 ms of real time (main's CI failed it, 2026-12-05). No fork
// happens while this is held, so nothing the bubble opens reaches a child. Nothing a bubble
// runs may start a process, which would wait on this lock for ever: the package hangs until
// its -timeout rather than failing.
func noForks(t *testing.T) {
	t.Helper()

	syscall.ForkLock.RLock()
	t.Cleanup(syscall.ForkLock.RUnlock)
}

// A BUBBLE THAT HOLDS FORKS BACK KEEPS A PROCESS'S START OUT UNTIL IT ENDS: a start begun while
// the bubble holds them returns only once the bubble has let go, where without the hold it
// returns while the bubble still runs.
//
// NOT PARALLEL: the hold lasts as long as the bubble spins, which would hold back every start
// of a parallel test meanwhile, and a start under a bound of real time
// (TestACommandTheStackRunsEndsAtItsBound's 300 ms) can run out before its child execs. A test
// that is not parallel runs before any parallel one is let go.
func TestABubbleHoldsAStartBackUntilItEnds(t *testing.T) {
	var attempted, returned, released atomic.Bool

	held := make(chan struct{})
	outcome := make(chan error, 1)

	go func() {
		<-held
		attempted.Store(true)

		cmd := exec.CommandContext(t.Context(), "true")
		err := cmd.Start()

		// WHETHER THE BUBBLE HAD LET GO, read the moment the start returned.
		early := !released.Load()

		returned.Store(true)

		if err == nil {
			err = cmd.Wait()
		}

		if err == nil && early {
			err = errors.New("the process was started while the bubble held forks back")
		}

		outcome <- err
	}()

	synctest.Test(t, func(t *testing.T) {
		noForks(t)

		// SAID BEFORE THE HOLD ENDS: cleanups run last registered first.
		t.Cleanup(func() { released.Store(true) })

		close(held)

		// THE START BEGUN, THEN LONG ENOUGH FOR AN UNHELD ONE TO RETURN: a bound of real work, since
		// the bubble's clock does not pass while it runs.
		for i := 0; i < 1_000_000 && !returned.Load(); i++ {
			if !attempted.Load() {
				i = 0
			}

			runtime.Gosched()
		}
	})

	select {
	case err := <-outcome:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the process's start never returned once the bubble let go")
	}
}

// bubbleBegins is a bubble's start whose first call is noForks.
var bubbleBegins = regexp.MustCompile(`synctest\.Test\(t, func\(t \*testing\.T\) \{\n\s*noForks\(t\)\n`)

// bubbleCalls is every way a bubble is begun, and aliasedSynctest an import of synctest under
// another name, whose bubbles the scan would not see.
var (
	bubbleCalls     = regexp.MustCompile(`synctest\.(Test|Run)\(`)
	aliasedSynctest = regexp.MustCompile(`(?m)^\s*(\w+|\.)\s+"testing/synctest"`)
)

// EVERY BUBBLE OF THIS PACKAGE'S HOLDS EVERY CHILD BACK: a bubble that did not would run one a
// parallel test's fork could hold a lock against.
func TestEveryBubbleHoldsForksBack(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("this package's tests were not found (%v)", err)
	}

	bubbles := 0

	for _, name := range files {
		// THIS FILE NAMES THE CALLS IT LOOKS FOR, and its one bubble is the hold's own proof.
		if name == "forksafe_test.go" {
			continue
		}

		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}

		for _, m := range aliasedSynctest.FindAllSubmatch(raw, -1) {
			if string(m[1]) != "import" {
				t.Errorf("%s imports testing/synctest as %s, whose bubbles this scan cannot see", name, m[1])
			}
		}

		all, held := len(bubbleCalls.FindAllIndex(raw, -1)), len(bubbleBegins.FindAllIndex(raw, -1))
		if held != all {
			t.Errorf("%s runs %d bubble(s), %d of which begin with noForks(t)", name, all, held)
		}

		bubbles += held
	}

	// THE SCAN SEES THE BUBBLES IT GUARDS, so a renamed call is not a guard that passes empty.
	if bubbles == 0 {
		t.Error("no bubble was found beginning with noForks(t)")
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

package guest

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
)

// noForks holds, from the start of the synctest bubble t is to its end, every child process
// from being started: the first call of every bubble of this package's.
//
// UNDER syscall.ForkLock's read lock, which os/exec's start holds for writing from its fork
// until the child execs: a fork by another parallel test while the bubble holds a descriptor
// open gives the child a copy of it until the child execs, and a copy of a settle marker's
// lock keeps that flock held. The marker's lock waits for it within a bound of the bubble's
// clock, which passes in no real time at all while the bubble sleeps between its polls, so
// the bubble's step finds a settle it cannot read and judges nothing: with the lock held by
// another descriptor, TestAnAgentThatLeftAProcessRunningIsSeenToEnd's timeline reloaded
// nothing, its bubble ran 13.7 ms of real time (main's CI failed it, 2026-12-05). Nothing a
// bubble runs may start a process, which would wait on this lock for ever.
func noForks(t *testing.T) {
	t.Helper()

	syscall.ForkLock.RLock()
	t.Cleanup(syscall.ForkLock.RUnlock)
}

// bubbleBegins is a bubble's start whose first call is noForks.
var bubbleBegins = regexp.MustCompile(`synctest\.Test\(t, func\(t \*testing\.T\) \{\n\s*noForks\(t\)\n`)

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
		// THIS FILE NAMES THE CALL IT LOOKS FOR, and holds no bubble.
		if name == "forksafe_test.go" {
			continue
		}

		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}

		all, held := strings.Count(string(raw), "synctest.Test("), len(bubbleBegins.FindAllIndex(raw, -1))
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

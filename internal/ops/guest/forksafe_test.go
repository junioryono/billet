package guest

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
)

// forkSafeBubble runs f in a synctest bubble, as synctest.Test does, with no child process
// started meanwhile: every bubble of this package's is run through it.
//
// UNDER syscall.ForkLock's read lock, for the bubble's whole life: a fork by another parallel
// test while the bubble holds a descriptor open gives the child a copy of it until the child
// execs, and a copy of a settle marker's lock keeps that flock held. The marker's lock waits
// for it within a bound of the bubble's clock, which passes in no real time at all while the
// bubble sleeps between its polls, so the bubble's step finds a settle it cannot read and
// judges nothing (TestAnAgentThatLeftAProcessRunningIsSeenToEnd, main's CI, 2026-12-05).
// Nothing a bubble runs may start a process, which would wait on this lock for ever.
func forkSafeBubble(t *testing.T, f func(*testing.T)) {
	t.Helper()

	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()

	synctest.Test(t, f)
}

// EVERY BUBBLE OF THIS PACKAGE'S IS FORK-SAFE: a test file that called synctest.Test itself
// would run a bubble a parallel test's fork could hold a lock against.
func TestEveryBubbleIsForkSafe(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("this package's tests were not found (%v)", err)
	}

	bubbles := 0

	for _, name := range files {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}

		bubbles += strings.Count(string(raw), "forkSafeBubble(t, ")

		if name != "forksafe_test.go" && strings.Contains(string(raw), "synctest.Test(") {
			t.Errorf("%s runs a bubble through synctest.Test, not forkSafeBubble", name)
		}
	}

	// THE SCAN SEES THE BUBBLES IT GUARDS, so a renamed helper is not a guard that passes empty.
	if bubbles == 0 {
		t.Error("no bubble was found run through forkSafeBubble")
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

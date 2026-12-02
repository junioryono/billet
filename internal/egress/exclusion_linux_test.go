//go:build linux

package egress

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// A LOOK AT THE EXCLUSION TELLS HELD FROM FREE BY THE KERNEL'S TABLE OF LOCKS, AND NEVER
// TAKES IT (#1197): a look that held it for an instant could make a starting node's
// Prepare find it held. Asked of a real flock on a real file.
func TestALookAtTheExclusionTellsHeldFromFreeWithoutTakingIt(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "egress.lock")

	if state, err := lookAt(path); err != nil || state.Held {
		t.Fatalf("a look before any holder = %+v, %v, want free", state, err)
	}

	e := exclusion{path: path}
	if err := e.take("/var/lib/billet/node/egress", func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}

	state, err := lookAt(path)
	if err != nil || !state.Held || state.Holder.PID != os.Getpid() ||
		state.Holder.StateDir != "/var/lib/billet/node/egress" {
		t.Fatalf("a look at a held exclusion = %+v, %v, want this process named", state, err)
	}

	// THE LOOK TOOK NOTHING: the holder still holds it, so another taker is refused.
	other := exclusion{path: path}
	if err := other.take("/elsewhere", func(string) error { return nil }); err == nil {
		other.release()
		t.Fatal("a second taker was given the exclusion while it was held")
	}

	e.release()

	if state, err := lookAt(path); err != nil || state.Held || state.Last.StateDir != "/var/lib/billet/node/egress" {
		t.Fatalf("a look once the holder let go = %+v, %v, want free, its record naming it as the last", state, err)
	}
}

// THE KERNEL'S TABLE IS READ AS THE KERNEL WRITES IT: a held flock by its device in hex and
// its inode, and the pid holding it, never a waiter's line or another kind of lock on
// another file; a line on the file that is not an exclusive holder's is could-not-tell.
func TestTheKernelsTableOfLocksIsReadAsItIsWritten(t *testing.T) {
	t.Parallel()

	dev := uint64(253<<8 | 1)

	for _, c := range []struct {
		name, table string
		pid         int
		held, fails bool
	}{
		{"a held flock", "1: FLOCK  ADVISORY  WRITE 4242 fd:01:131236 0 EOF\n", 4242, true, false},
		{"a waiter only", "1: -> FLOCK  ADVISORY  WRITE 4243 fd:01:131236 0 EOF\n", 0, false, false},
		{"a posix lock", "1: POSIX  ADVISORY  WRITE 4242 fd:01:131236 0 EOF\n", 0, false, false},
		{"another inode", "1: FLOCK  ADVISORY  WRITE 4242 fd:01:131237 0 EOF\n", 0, false, false},
		{"another device", "1: FLOCK  ADVISORY  WRITE 4242 fd:02:131236 0 EOF\n", 0, false, false},
		{"among others", "1: POSIX  ADVISORY  READ 1 00:1a:12 0 EOF\n2: FLOCK  ADVISORY  WRITE 4242 fd:01:131236 0 " +
			"EOF\n", 4242, true, false},
		{"a shared flock", "1: FLOCK  ADVISORY  READ 4242 fd:01:131236 0 EOF\n", 0, false, true},
		{"no pid", "1: FLOCK  ADVISORY  WRITE ? fd:01:131236 0 EOF\n", 0, false, true},
	} {
		pid, held, err := flockHeld(strings.NewReader(c.table), dev, 131236)
		if c.fails != (err != nil) || held != c.held || pid != c.pid {
			t.Errorf("%s: flockHeld = %d, %t, %v, want %d, %t and an error: %t", c.name, pid, held, err, c.pid, c.held,
				c.fails)
		}
	}
}

// THE NAMESPACE NAMES THE FILE: one per network namespace, so a test's throwaway namespace
// owns its own tables and the host's stays its node's.
func TestTheExclusionIsNamedForTheNetworkNamespace(t *testing.T) {
	t.Parallel()

	path, err := ExclusionPath()
	if err != nil {
		t.Skipf("this process's network namespace cannot be read here: %v", err)
	}

	var st syscall.Stat_t
	if err := syscall.Stat("/proc/self/ns/net", &st); err != nil {
		t.Fatal(err)
	}

	if !strings.HasPrefix(path, ExclusionDir+"/egress-") || !strings.HasSuffix(path, "-"+
		strconv.FormatUint(st.Ino, 10)+".lock") {
		t.Errorf("the exclusion is %s, want one under %s named for inode %d", path, ExclusionDir, st.Ino)
	}
}

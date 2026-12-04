//go:build linux

package egress

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A LOOK AT THE EXCLUSION TELLS HELD FROM FREE BY THE KERNEL'S TABLE OF LOCKS, AND NEVER
// TAKES IT (#1197): a look that held it for an instant could make a starting node's
// Prepare find it held. Asked of a real flock on a real file.
func TestALookAtTheExclusionTellsHeldFromFreeWithoutTakingIt(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "egress.lock")

	if state, err := lookAt(path, aLook); err != nil || state.Held {
		t.Fatalf("a look before any holder = %+v, %v, want free", state, err)
	}

	e := exclusion{path: path}
	if err := e.take("/var/lib/billet/node/egress", func(Holder) error { return nil }); err != nil {
		t.Fatal(err)
	}

	state, err := lookAt(path, aLook)
	if err != nil || !state.Held || state.Holder.PID != os.Getpid() ||
		state.Holder.StateDir != "/var/lib/billet/node/egress" {
		t.Fatalf("a look at a held exclusion = %+v, %v, want this process named", state, err)
	}

	// THE LOOK TOOK NOTHING: the holder still holds it, so another taker is refused.
	other := exclusion{path: path}
	if err := other.take("/elsewhere", func(Holder) error { return nil }); err == nil {
		other.release()
		t.Fatal("a second taker was given the exclusion while it was held")
	}

	e.release()

	if state, err := lookAt(path, aLook); err != nil || state.Held || state.Last.StateDir != "/var/lib/billet/node/egress" {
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

// A MUTATING nft HOLDS THE EXCLUSION FOR AS LONG AS IT RUNS (#1297): the lock is the open
// file's, so a child handed a descriptor of it keeps a successor out until it exits, even
// once its owner has let it go; a script a killed owner had started cannot commit after the
// tables are another's. Through the Host's own runner, with sh standing in for nft (`sh -f -`
// reads its script from standard input, as nft does).
func TestAMutatingNftHoldsTheExclusionUntilItEnds(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lock := filepath.Join(dir, "egress.lock")
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")

	h := NewHost(filepath.Join(dir, "egress"), slog.Default(), WithExclusionFile(lock))
	h.nftBin = "/bin/sh"

	if err := h.owner.take(h.stateDir, func(Holder) error { return nil }); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() {
		// THE CHILD HOLDS IT ITSELF: its own descriptor 3, which it proves before it says it began.
		_, err := h.run(t.Context(), "test -e /proc/self/fd/3 || exit 7\n: > "+started+
			"\nwhile [ ! -e "+release+" ]; do sleep 0.05; done\n", "-f", "-")
		done <- err
	}()

	waitFor(t, started)

	// THE OWNER LETS IT GO; THE CHILD STILL HOLDS IT.
	h.Close()

	successor := exclusion{path: lock}
	if err := successor.take(filepath.Join(dir, "other"), func(Holder) error { return nil }); err == nil {
		successor.release()
		t.Fatal("a successor took the exclusion while a mutating nft its owner started still ran")
	} else if !errors.Is(err, ErrExclusionHeld) {
		t.Fatalf("the successor's take = %v, want the exclusion held", err)
	}

	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := <-done; err != nil {
		t.Fatalf("the stand-in nft: %v", err)
	}

	waitReleased(t, lock)

	if err := successor.take(filepath.Join(dir, "other"), func(Holder) error { return nil }); err != nil {
		t.Fatalf("the successor could not take the exclusion once the child had ended: %v", err)
	}

	successor.release()
}

// A LISTING HOLDS NOTHING: only a script loaded with -f changes the tables, and a check
// with -c changes nothing either.
func TestOnlyALoadedScriptIsHandedTheExclusion(t *testing.T) {
	t.Parallel()

	for args, want := range map[string]bool{
		"-f -": true, "-c -f -": false, "-j list map bridge billet_egress guests": false, "list ruleset": false,
	} {
		if got := mutates(strings.Fields(args)); got != want {
			t.Errorf("mutates(%q) = %t, want %t", args, got, want)
		}
	}
}

// waitFor waits, within a bound, for path to exist.
func waitFor(t *testing.T, path string) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for {
		if _, err := os.Stat(path); err == nil {
			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("%s did not appear within 10s", path)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// A LOOK TAKES NOTHING, AND A LOCK TAKEN OR MADE WHILE IT LOOKS IS COULD-NOT-TELL (#1297):
// paused between its two reads, a taker gets the exclusion, so the look held nothing, and
// the look's second read refuses to call it free.
func TestALookTakesNothingAndRefusesALockTakenWhileItLooks(t *testing.T) {
	t.Parallel()

	for _, made := range []bool{true, false} {
		t.Run(map[bool]string{true: "a free lock", false: "a missing lock"}[made], func(t *testing.T) {
			t.Parallel()

			lock := filepath.Join(t.TempDir(), "egress.lock")

			if made {
				if err := os.WriteFile(lock, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			taker := exclusion{path: lock}
			t.Cleanup(taker.release)

			var tookErr error

			l := aLook
			l.between = func() { tookErr = taker.take("/var/lib/billet/node/egress", func(Holder) error { return nil }) }

			state, err := lookAt(lock, l)
			if tookErr != nil {
				t.Fatalf("a taker could not take the exclusion while a look was paused inside it: %v", tookErr)
			}

			want := map[bool]string{true: "was taken while it was looked at", false: "was made while it was looked at"}[made]
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("a look over a lock taken while it looked = %+v, %v, want could-not-tell: %s", state, err, want)
			}
		})
	}
}

// A LOOK FROM ANOTHER PID NAMESPACE CANNOT TELL A FREE LOCK (#1297): the kernel's table of
// locks shows it only the holders it can name, so a free reading there is could-not-tell,
// never free.
func TestALookFromAnotherPIDNamespaceCannotTellAFreeLock(t *testing.T) {
	t.Parallel()

	lock := filepath.Join(t.TempDir(), "egress.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	asked := false
	inner := look{inInitialPIDNamespace: func() (bool, error) {
		asked = true

		return false, nil
	}}

	state, err := lookAt(lock, inner)
	if err == nil || !strings.Contains(err.Error(), "reads as free, and this process is not in the") {
		t.Fatalf("a look at a free lock from another pid namespace = %+v, %v, want could-not-tell", state, err)
	}

	if !asked {
		t.Error("the look did not ask whether its pid namespace shows every holder")
	}

	// AND FROM THE INITIAL ONE, THE SAME LOCK IS FREE.
	if state, err := lookAt(lock, aLook); err != nil || state.Held {
		t.Fatalf("a look at a free lock from the initial pid namespace = %+v, %v, want free", state, err)
	}
}

// A HOST HOLDING NO EXCLUSION RUNS NO nft THAT CHANGES THE TABLES (#1297): its own runner
// refuses before anything starts, whatever asks it.
func TestAHostHoldingNoExclusionRunsNoMutatingNft(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")

	h := NewHost(filepath.Join(dir, "egress"), slog.Default(), WithExclusionFile(filepath.Join(dir, "egress.lock")))
	h.nftBin = "/bin/sh"

	if _, err := h.run(t.Context(), ": > "+marker+"\n", "-f", "-"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("a mutating nft run by a host holding no exclusion = %v, want ErrNotReady", err)
	}

	if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the refused nft ran anyway: %v", err)
	}
}

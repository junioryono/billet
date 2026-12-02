//go:build linux

package guestcheckout

import (
	"bufio"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// realMount is a checkout on a real ext4 of its own, loop-mounted, owned by nobody: a
// guest's checkout as its agent mounts it. It needs root, mkfs.ext4 and loop devices,
// and mounts, so it runs only when BILLET_TEST_LOOP_EXT4=1 asks, inside a mount
// namespace of its own (`sudo unshare -m`, as the shared test host's rules require).
func realMount(t *testing.T) (*Mount, string) {
	t.Helper()

	if os.Getenv("BILLET_TEST_LOOP_EXT4") != "1" {
		t.Skip("BILLET_TEST_LOOP_EXT4=1 runs this as root, in a mount namespace of its own")
	}

	if os.Geteuid() != 0 {
		t.Fatal("BILLET_TEST_LOOP_EXT4=1 asks for a real freeze, which needs root")
	}

	// NOT gitBinary, which skips as root: these fixtures are handed to nobody below.
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git on this machine")
	}

	work := t.TempDir()

	// TRAVERSABLE BY THE OWNER, as /work is in a guest: a test's directories are 0700.
	for d := work; d != filepath.Dir(d) && d != os.TempDir(); d = filepath.Dir(d) {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	image := filepath.Join(work, "checkout.img")
	dir := filepath.Join(work, "work", "owner", "name")

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(image, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Truncate(image, 64<<20); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{"mkfs.ext4", "-q", "-F", image}, {"mount", "-o", "loop,noatime", image, dir}} {
		if out, err := exec.CommandContext(t.Context(), args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}

	t.Cleanup(func() {
		if err := unix.Unmount(dir, unix.MNT_DETACH); err != nil {
			t.Errorf("unmount the test's checkout: %v", err)
		}
	})

	// THE CHECKOUT AS ITS AGENT LEAVES IT: a repository whose work is pushed, owned by the
	// runner account (nobody here), with ext4's lost+found root's beside it.
	r := &repo{t: t, bin: git, dir: dir}
	r.git("init", "-q", "-b", "main")
	// A NETWORK REMOTE, as a clone's is, its push recorded as a fetch records it.
	r.git("remote", "add", "origin", "https://example.com/acme/test.git")
	r.write("a.txt", "a\n")
	r.commit("first")
	r.pushed()

	// THE REPOSITORY AND THE ROOT ARE THE OWNER'S, AND lost+found STAYS ROOT'S, as mkfs
	// made it and the agent leaves it: the report reads it as nothing of the owner's.
	for _, args := range [][]string{{"-R", "65534:65534", dir + "/.git", dir + "/a.txt"}, {"65534:65534", dir}} {
		if out, err := exec.CommandContext(t.Context(), "chown", args...).CombinedOutput(); err != nil {
			t.Fatalf("chown: %v\n%s", err, out)
		}
	}

	var lf unix.Stat_t
	if err := unix.Stat(filepath.Join(dir, lostFound), &lf); err != nil || lf.Uid != 0 || lf.Mode&0o777 != 0o700 {
		t.Fatalf("the fixture's lost+found is not root's own: %+v, %v", lf, err)
	}

	m := &Mount{Git: Git{Dir: dir, Binary: git}}

	// THE WATCHDOG, run before the unmount: a test that fails while the checkout is frozen
	// must not leave the shared host's writes to it blocked in the kernel.
	t.Cleanup(func() {
		if err := m.Thaw(t.Context()); err != nil {
			t.Errorf("thaw the test's checkout: %v", err)
		}
	})

	return m, dir
}

// writeIn writes name in dir from a goroutine of its own, and answers when it landed.
func writeIn(t *testing.T, dir, name string) <-chan error {
	t.Helper()

	done := make(chan error, 1)

	go func() { done <- os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644) }()

	return done
}

// landed reports whether a write landed within wait.
func landed(done <-chan error, wait time.Duration) bool {
	select {
	case err := <-done:
		return err == nil
	case <-time.After(wait):
		return false
	}
}

// A REAL FREEZE HOLDS A WRITE UNTIL IT IS LET GO, and the report under it is read as
// the checkout's owner, without writing anything.
func TestAFrozenCheckoutHoldsEveryWriteAndStillReports(t *testing.T) {
	m, dir := realMount(t)

	thaw, err := m.Freeze()
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}

	held := writeIn(t, dir, "while-frozen.txt")

	if landed(held, 500*time.Millisecond) {
		thaw()
		t.Fatal("a write landed in a frozen checkout")
	}

	rep := m.Report(t.Context())

	thaw()

	if rep.State != Saved {
		t.Fatalf("a pushed checkout, frozen, answered %+v", rep)
	}

	if !landed(held, 10*time.Second) {
		t.Fatal("the write never landed once the checkout was let go")
	}

	// LET GO AGAIN IS NOTHING: a thaw is safe to call twice, and a checkout already thawed
	// is thawed again at a service's start without an error.
	thaw()

	if err := m.Thaw(t.Context()); err != nil {
		t.Fatalf("a thaw at start of a checkout not frozen: %v", err)
	}

	if rep := m.Report(t.Context()); rep.State != Unsaved || len(rep.Uncommitted) != 1 {
		t.Fatalf("the file written once let go was not reported: %+v", rep)
	}
}

// ONLY A FILESYSTEM'S ROOT IS FROZEN: a directory on the guest's own root would freeze
// the root.
func TestOnlyACheckoutThatIsAFilesystemsRootIsFrozen(t *testing.T) {
	m, dir := realMount(t)

	inside := filepath.Join(dir, "sub")
	if err := os.Mkdir(inside, 0o755); err != nil {
		t.Fatal(err)
	}

	// A DIRECTORY OF THE CHECKOUT'S OWN FILESYSTEM, BIND-MOUNTED ELSEWHERE: a root of a mount,
	// on the right device, and still not the filesystem's root, whose freeze would hold
	// what its report never reads.
	bound := filepath.Join(t.TempDir(), "bound")
	if err := os.Mkdir(bound, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := unix.Mount(inside, bound, "", unix.MS_BIND, ""); err != nil {
		t.Fatalf("bind-mount a directory of the checkout: %v", err)
	}

	t.Cleanup(func() {
		if err := unix.Unmount(bound, unix.MNT_DETACH); err != nil {
			t.Errorf("unmount the bind: %v", err)
		}
	})

	for _, d := range []string{inside, t.TempDir(), bound} {
		thaw, err := (&Mount{Git: Git{Dir: d, Binary: m.Binary}}).Freeze()
		if !errors.Is(err, errNotMounted) {
			if thaw != nil {
				thaw()
			}

			t.Fatalf("froze %s, which is not a filesystem's root: %v", d, err)
		}
	}

	// A FILESYSTEM MOUNTED INSIDE THE CHECKOUT hides what is under it from a report.
	if err := unix.Mount("tmpfs", inside, "tmpfs", 0, "size=1m"); err != nil {
		t.Fatalf("mount inside the checkout: %v", err)
	}

	defer func() {
		if err := unix.Unmount(inside, unix.MNT_DETACH); err != nil {
			t.Errorf("unmount inside the checkout: %v", err)
		}
	}()

	thaw, err := m.Freeze()
	if !errors.Is(err, errMountedBeneath) {
		if thaw != nil {
			thaw()
		}

		t.Fatalf("froze a checkout with a filesystem mounted inside it: %v", err)
	}
}

// THROUGH THE SERVICE: a freeze answered saved holds the checkout until its asker closes
// the connection, as a node does once its VMM is signalled.
func TestTheServiceHoldsARealFreezeUntilItsAskerLetsGo(t *testing.T) {
	m, dir := realMount(t)

	near, far := net.Pipe()
	done := make(chan error, 1)

	go func() {
		defer far.Close()

		done <- (&Server{Checkout: m}).Answer(t.Context(), far)
	}()

	if _, err := io.WriteString(near, RequestFreeze+"\n"); err != nil {
		t.Fatal(err)
	}

	rep, err := ReadReport(bufio.NewReader(near))
	if err != nil || rep.State != Saved {
		t.Fatalf("a freeze answered %+v, %v", rep, err)
	}

	held := writeIn(t, dir, "while-held.txt")
	if landed(held, 500*time.Millisecond) {
		t.Fatal("a write landed while the freeze was held")
	}

	if err := near.Close(); err != nil {
		t.Fatal(err)
	}

	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if !landed(held, 10*time.Second) {
		t.Fatal("the write never landed once the asker let go")
	}

	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Join(dir, "while-held.txt"), &st); err != nil {
		t.Fatal(err)
	}
}

// A FREEZE WHOSE HOLDER WENT AWAY IS LET GO AT THE SERVICE'S NEXT START: a service killed
// while it held one never thawed it, and its restart's thaw does.
func TestAStartLetsGoOfAFreezeItsLastRunLeft(t *testing.T) {
	m, dir := realMount(t)

	// THE SERVICE THAT FROZE IT, killed holding it: its record kept, its thaw never run.
	const bound = 2 * time.Second

	m.Record, m.Bound = filepath.Join(t.TempDir(), "checkout-freeze"), bound

	if _, err := m.Freeze(); err != nil {
		t.Fatalf("freeze: %v", err)
	}

	frozen := time.Now()

	if _, err := os.Stat(m.Record); err != nil {
		t.Fatalf("a freeze kept no record of its deadline: %v", err)
	}

	held := writeIn(t, dir, "after-a-crash.txt")
	if landed(held, 300*time.Millisecond) {
		t.Fatal("a write landed in a frozen checkout")
	}

	// THE NEXT START, a Mount of its own reading what the last one kept.
	next := &Mount{Git: m.Git, Record: m.Record, Bound: bound}
	thawed := make(chan error, 1)

	go func() { thawed <- next.Thaw(t.Context()) }()

	if landed(held, bound/2) {
		t.Fatal("the start let the freeze go before the bound its last run recorded")
	}

	if err := <-thawed; err != nil {
		t.Fatalf("the start's thaw of a checkout left frozen: %v", err)
	}

	if since := time.Since(frozen); since < bound-100*time.Millisecond {
		t.Fatalf("the start let the freeze go %s after it was made, before its bound of %s", since, bound)
	}

	if !landed(held, 10*time.Second) {
		t.Fatal("the write never landed once the start let the freeze go")
	}

	if _, err := os.Stat(m.Record); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the record of a freeze let go is still there: %v", err)
	}
}

// A START WAITS OUT THE BOUND OF A FREEZE ITS LAST RUN LEFT, by the record that run kept,
// and no longer: none kept is nothing to wait for, a deadline passed is none, and a record
// it cannot read is the whole bound. Needs no root.
func TestAStartWaitsOutTheBoundOfAFreezeItsLastRunKept(t *testing.T) {
	t.Parallel()

	record := filepath.Join(t.TempDir(), "checkout-freeze")
	m := &Mount{Git: Git{Dir: filepath.Join(t.TempDir(), "never-mounted")}, Record: record, Bound: 20 * time.Second}

	if wait := m.heldUntil(); wait != 0 {
		t.Fatalf("no record waits %s", wait)
	}

	// NO RECORD IS NO WAIT: a start goes straight to the checkout, which here is not
	// mounted yet, as its command allows.
	if err := m.Thaw(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a start with no record and no checkout answered %v, want the checkout absent", err)
	}

	// A PENDING RECORD, a freeze not known to hold yet, waits the whole bound.
	if err := m.record(true); err != nil {
		t.Fatal(err)
	}

	if wait := m.heldUntil(); wait != 20*time.Second {
		t.Fatalf("a pending record waits %s, want the whole bound", wait)
	}

	now, err := boottime()
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		body     string
		min, max time.Duration
	}{
		"held for 10s more": {body: strconv.FormatInt(int64(now+10*time.Second), 10), min: 9 * time.Second,
			max: 10 * time.Second},
		"past its deadline": {body: strconv.FormatInt(int64(now-time.Second), 10)},
		"unreadable":        {body: "not a time", min: 20 * time.Second, max: 20 * time.Second},
		"past any bound":    {body: strconv.FormatInt(int64(now+time.Hour), 10), min: 20 * time.Second, max: 20 * time.Second},
	} {
		if err := os.WriteFile(record, []byte(tc.body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		if wait := m.heldUntil(); wait < tc.min || wait > tc.max {
			t.Errorf("%s: waits %s, want between %s and %s", name, wait, tc.min, tc.max)
		}
	}

	// A FREEZE'S OWN RECORD is its bound from now.
	if err := m.record(false); err != nil {
		t.Fatal(err)
	}

	if wait := m.heldUntil(); wait < 19*time.Second || wait > 20*time.Second {
		t.Fatalf("a freeze's own record waits %s, want its bound", wait)
	}

	if err := m.forget(); err != nil || m.heldUntil() != 0 {
		t.Fatalf("a record forgotten still waits: %v", err)
	}
}

// NO FREEZE IS MADE ONCE A THAW COULD NOT BE: its failure would forget the record the
// next start lets go by. Needs no root.
func TestNoFreezeIsMadeOnceAThawCouldNotBe(t *testing.T) {
	t.Parallel()

	m := &Mount{Git: Git{Dir: t.TempDir()}}
	m.failed.Store(true)

	if thaw, err := m.Freeze(); !errors.Is(err, errThawFailed) || thaw != nil {
		t.Fatalf("a freeze after a failed thaw answered %v", err)
	}
}

// A CHECKOUT NO FREEZE IS MADE ON KEEPS NO SERVICE DOWN: its start lets go of nothing, and
// answers so it may serve, as a checkout not yet mounted does. Needs no root.
func TestAStartOnACheckoutNoFreezeIsMadeOnServes(t *testing.T) {
	t.Parallel()

	m := &Mount{Git: Git{Dir: t.TempDir()}, Record: filepath.Join(t.TempDir(), "checkout-freeze")}

	if err := m.Thaw(t.Context()); err != nil {
		t.Fatalf("a start on a directory that is not a mount answered %v, want it to serve", err)
	}
}

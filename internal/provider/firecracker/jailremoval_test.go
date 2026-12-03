package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// claimsOf are the claim files that name a jail's uid and tap.
func claimsOf(h *harness, res resources) []string {
	return []string{
		filepath.Join(h.p.claimsDir("uids"), strconv.Itoa(res.UID)),
		filepath.Join(h.p.claimsDir("taps"), res.Tap),
	}
}

// A JAIL THAT WOULD NOT GO KEEPS ITS CLAIMS (#1284): it still names its uid and its tap, so
// releasing them would let another launch take what the jail names; the Destroy that removes
// it releases them.
func TestADestroyWhoseJailWouldNotGoKeepsItsClaims(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.UID == 0 || res.Tap == "" {
		t.Fatalf("the launch's resources = %+v, %v, so this proves nothing", res, err)
	}

	var refused atomic.Bool

	h.p.removeJailFn = func(j jail) error {
		if refused.CompareAndSwap(false, true) {
			return errors.New("firecracker: remove the jail: device or resource busy")
		}

		return j.remove()
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("a Destroy whose jail would not go succeeded")
	}

	for _, claim := range claimsOf(h, res) {
		if !claimExists(t, claim) {
			t.Errorf("the claim %s was released while the jail that names it stayed", claim)
		}
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("the Destroy that removes the jail: %v", err)
	}

	for _, claim := range claimsOf(h, res) {
		if claimExists(t, claim) {
			t.Errorf("the claim %s stayed once its jail had gone", claim)
		}
	}
}

// A FAILED LAUNCH WHOSE JAIL WOULD NOT GO KEEPS ITS CLAIMS TOO (#1284), for the Destroy that
// removes it.
func TestAnUnwindWhoseJailWouldNotGoKeepsItsClaims(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.refuse = func(bin string, args []string) error {
		if bin == ipBinary && slices.Contains(args, "master") {
			return errors.New("RTNETLINK answers: Operation not permitted")
		}

		return nil
	}

	var asked atomic.Int32

	h.p.removeJailFn = func(jail) error {
		asked.Add(1)

		return errors.New("firecracker: remove the jail: device or resource busy")
	}

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil ||
		!strings.Contains(err.Error(), "device or resource busy") {
		t.Fatalf("a launch whose tap could not be bridged and whose jail would not go = %v", err)
	}

	if asked.Load() == 0 {
		t.Fatal("the unwind never reached the jail's removal, so this proves nothing")
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.UID == 0 || res.Tap == "" {
		t.Fatalf("the failed launch's resources = %+v, %v, want its jail kept with them", res, err)
	}

	for _, claim := range claimsOf(h, res) {
		if !claimExists(t, claim) {
			t.Errorf("the claim %s was released while the jail that names it stayed", claim)
		}
	}
}

// A JAIL'S REMOVAL THAT STOPS PARTWAY LEAVES WHAT SAYS WHOSE IT IS (#1284): the owner marker
// and the record of what the host allocated go last, so a later Destroy can still read and
// authorise the jail, and finish.
func TestAJailsRemovalLeavesItsOwnershipUntilLast(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root removes a directory whatever its mode")
	}

	j := jail{base: t.TempDir(), execName: "firecracker", id: theInstance}

	stuck := filepath.Join(j.root(), "dev")
	if err := os.MkdirAll(stuck, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(stuck, "node"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{j.ownerFile(), j.resourceFile(), filepath.Join(j.dir(), "billet-other")} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A DIRECTORY ITS ENTRIES CANNOT BE REMOVED FROM, as a removal that stops on what the kernel
	// holds.
	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(stuck, 0o700); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("give the directory its mode back: %v", err)
		}
	})

	if err := j.remove(); err == nil {
		t.Fatal("a removal that could not empty the chroot succeeded")
	}

	for _, path := range []string{j.ownerFile(), j.resourceFile()} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s went before the removal stopped: %v", filepath.Base(path), err)
		}
	}

	if err := os.Chmod(stuck, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := j.remove(); err != nil {
		t.Fatalf("the removal asked again: %v", err)
	}

	if _, err := os.Stat(j.dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the jail is still there: %v", err)
	}
}

// AND PAST THE CHROOT, WHAT SAYS WHOSE IT IS STILL GOES LAST (#1284): every other entry beside
// it first, then the resources record, then the owner marker.
func TestAJailsRemovalBesideTheChrootLeavesItsOwnershipUntilLast(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root removes a directory whatever its mode")
	}

	j := jail{base: t.TempDir(), execName: "firecracker", id: theInstance}

	if err := os.MkdirAll(j.root(), 0o700); err != nil {
		t.Fatal(err)
	}

	stuck := filepath.Join(j.dir(), "billet-stuck")
	if err := os.MkdirAll(stuck, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(stuck, "held"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// AND THE CGROUP'S RECORDS, which sort ahead of the stuck entry (#1392).
	kept := []string{
		j.ownerFile(), j.resourceFile(), filepath.Join(j.dir(), hadCgroupFile), filepath.Join(j.dir(), pendingCgroupFile),
	}

	for _, path := range kept {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Chmod(stuck, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(stuck, 0o700); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("give the directory its mode back: %v", err)
		}
	})

	if err := j.remove(); err == nil {
		t.Fatal("a removal that could not empty an entry beside the chroot succeeded")
	}

	for _, path := range kept {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s went before the removal stopped: %v", filepath.Base(path), err)
		}
	}
}

// A LINK AT THE JAIL'S OWN PATH IS UNLINKED ITSELF, NEVER FOLLOWED (#1284): every removal resolves
// through it, so what it names would be emptied.
func TestALinkAtAJailsPathIsNotFollowed(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	target := filepath.Join(base, "elsewhere")

	if err := os.MkdirAll(filepath.Join(target, "root"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(target, "billet-owner"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// WHAT THE LINK NAMES HOLDS A SOCKET OF ITS OWN, which must not be taken for this jail's.
	theirs := filepath.Join(target, "root", "run", "firecracker.socket")
	if err := os.MkdirAll(filepath.Dir(theirs), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(theirs, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}

	j := jail{base: base, execName: "firecracker", id: theInstance}
	if err := os.MkdirAll(filepath.Dir(j.dir()), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, j.dir()); err != nil {
		t.Fatal(err)
	}

	if err := j.remove(); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if _, err := os.Lstat(j.dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the link at the jail's path was left: %v", err)
	}

	for _, path := range []string{filepath.Join(target, "root"), filepath.Join(target, "billet-owner"), theirs} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("what the link names lost %s: %v", filepath.Base(path), err)
		}
	}
}

// THE VMM'S SOCKET GOES BEFORE ITS PID FILE (#1284): one left with no pid file beside it is a
// VMM no later Destroy can tell gone.
func TestAJailsRemovalTakesTheSocketBeforeThePidFile(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root removes a directory whatever its mode")
	}

	j := jail{base: t.TempDir(), execName: "firecracker", id: theInstance}

	if err := os.MkdirAll(filepath.Dir(j.socket()), 0o700); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{j.socket(), j.pidFile()} {
		if err := os.WriteFile(path, []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// THE SOCKET CANNOT GO, so the removal stops there; a removal that took the chroot in
	// whatever order would take the pid file and leave the socket.
	run := filepath.Dir(j.socket())
	if err := os.Chmod(run, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(run, 0o700); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("give the directory its mode back: %v", err)
		}
	})

	if err := j.remove(); err == nil {
		t.Fatal("a removal that could not take the socket succeeded")
	}

	if _, err := os.Stat(j.pidFile()); err != nil {
		t.Errorf("the pid file went while the socket stayed, which no later Destroy can tell gone: %v", err)
	}
}

// A DIRECTORY UNDER THE SOCKET'S NAME DOES NOT WEDGE THE REMOVAL (#1284): only a VMM makes one,
// and an unlink of it would refuse every Destroy for ever.
func TestADirectoryUnderTheSocketsNameDoesNotWedgeTheRemoval(t *testing.T) {
	t.Parallel()

	j := jail{base: t.TempDir(), execName: "firecracker", id: theInstance}

	if err := os.MkdirAll(j.socket(), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(j.socket(), "inside"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := j.remove(); err != nil {
		t.Fatalf("a directory under the socket's name wedged the removal: %v", err)
	}

	if _, err := os.Stat(j.dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the jail is still there: %v", err)
	}
}

// A LINK THE VMM LEFT AT ITS CHROOT'S run IS UNLINKED, NEVER FOLLOWED (#1284): the socket's
// unlink resolves through it, so what it names would lose a socket of its own, another jail's.
func TestALinkAtTheChrootsRunIsNotFollowed(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	j := jail{base: base, execName: "firecracker", id: theInstance}

	other := filepath.Join(base, "another-jail-run")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}

	victim := filepath.Join(other, filepath.Base(j.socket()))
	if err := os.WriteFile(victim, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(j.root(), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(other, filepath.Dir(j.socket())); err != nil {
		t.Fatal(err)
	}

	if err := j.remove(); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("another jail's socket, through a link at this chroot's run, was unlinked: %v", err)
	}

	if _, err := os.Lstat(j.dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the jail is still there: %v", err)
	}
}

// A LINK AT run THAT STAYS WITHIN THE CHROOT IS UNLINKED ITSELF, NEVER FOLLOWED (#1284): what it
// names keeps its own socket.
func TestALinkAtRunWithinTheChrootIsUnlinkedItself(t *testing.T) {
	t.Parallel()

	j := jail{base: t.TempDir(), execName: "firecracker", id: theInstance}

	inside := filepath.Join(j.root(), "elsewhere")
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatal(err)
	}

	kept := filepath.Join(inside, filepath.Base(j.socket()))
	if err := os.WriteFile(kept, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("elsewhere", filepath.Dir(j.socket())); err != nil {
		t.Fatal(err)
	}

	if err := removeSocketBeneath(j); err != nil {
		t.Fatalf("removeSocketBeneath: %v", err)
	}

	if _, err := os.Lstat(filepath.Dir(j.socket())); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the link at run was left: %v", err)
	}

	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("what the link at run named lost its socket: %v", err)
	}
}

// A LOOKUP THAT FAILS STOPS THE REMOVAL BEFORE THE PID FILE GOES (#1284): only proof the socket is
// not there lets the chroot be emptied in whatever order.
func TestASocketLookupThatFailsKeepsThePidFile(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode")
	}

	j := jail{base: t.TempDir(), execName: "firecracker", id: theInstance}

	run := filepath.Dir(j.socket())
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{j.socket(), j.pidFile()} {
		if err := os.WriteFile(path, []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A run THAT CANNOT BE READ, so whether the socket is there cannot be told.
	if err := os.Chmod(run, 0o000); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(run, 0o700); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("give the directory its mode back: %v", err)
		}
	})

	if err := j.remove(); err == nil {
		t.Fatal("a removal whose socket could not be looked up succeeded")
	}

	if _, err := os.Stat(j.pidFile()); err != nil {
		t.Fatalf("the pid file went while whether the socket was there could not be told: %v", err)
	}
}

// A DIRECTORY UNDER THE SOCKET'S NAME THAT WILL NOT GO KEEPS THE PID FILE (#1284): the jail's
// removal stops before the pid file can go, rather than leave what vmmPID reads as a socket with
// no pid file beside it.
func TestADirectoryUnderTheSocketsNameThatWillNotGoKeepsThePidFile(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root removes a directory whatever its mode")
	}

	j := jail{base: t.TempDir(), execName: "firecracker", id: theInstance}

	held := filepath.Join(j.socket(), "held")
	if err := os.MkdirAll(held, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(held, "inside"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(j.pidFile(), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(held, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(held, 0o700); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("give the directory its mode back: %v", err)
		}
	})

	if err := j.remove(); err == nil {
		t.Fatal("a removal whose socket's directory would not go succeeded")
	}

	if _, err := os.Stat(j.pidFile()); err != nil {
		t.Fatalf("the pid file went while the socket's directory stayed: %v", err)
	}
}

// A DIRECTORY UNDER THE SOCKET'S NAME GOES BEFORE THE PID FILE (#1284), as a socket does: by
// any account, root's among them.
func TestADirectoryUnderTheSocketsNameGoesBeforeThePidFile(t *testing.T) {
	t.Parallel()

	j := jail{base: t.TempDir(), execName: "firecracker", id: theInstance}

	if err := os.MkdirAll(filepath.Join(j.socket(), "deeper"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(j.pidFile(), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := removeSocketBeneath(j); err != nil {
		t.Fatalf("removeSocketBeneath: %v", err)
	}

	if _, err := os.Lstat(j.socket()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the directory under the socket's name was left: %v", err)
	}

	if _, err := os.Stat(j.pidFile()); err != nil {
		t.Fatalf("the pid file went with the socket: %v", err)
	}
}

// THE CGROUP'S RECORDS GO BEFORE WHAT SAYS WHOSE THE JAIL IS (#1392, #1284): a record that will
// not go leaves the jail still owned, so a later Destroy can still read and authorise it.
func TestAJailsRemovalTakesTheCgroupRecordsBeforeItsOwnership(t *testing.T) {
	t.Parallel()

	for _, record := range []string{hadCgroupFile, pendingCgroupFile} {
		t.Run(record, func(t *testing.T) {
			t.Parallel()

			removalKeepsOwnershipPast(t, record)
		})
	}
}

// removalKeepsOwnershipPast removes a jail whose record will not go and requires its ownership
// still there, and the removal's refusal to name that record.
func removalKeepsOwnershipPast(t *testing.T, record string) {
	t.Helper()

	j := jail{base: t.TempDir(), execName: "firecracker", id: theInstance}

	if err := os.MkdirAll(j.root(), 0o700); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{j.ownerFile(), j.resourceFile()} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A RECORD THAT WILL NOT GO: a directory, not empty, under its name.
	if err := os.MkdirAll(filepath.Join(j.dir(), record, "held"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := j.remove(); err == nil || !strings.Contains(err.Error(), record) {
		t.Fatalf("a removal whose cgroup record would not go = %v, want refused naming it", err)
	}

	for _, path := range []string{j.ownerFile(), j.resourceFile()} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s went before the cgroup's record: %v", filepath.Base(path), err)
		}
	}
}

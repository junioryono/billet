package firecracker

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

// NOTHING IS DESTROYED UNTIL THE VMM IS PROVABLY STOPPED.
//
// This is the failure the inventory exists to prevent, reached through teardown.
// The jail holds the pid file, which is the ONLY handle for ever stopping this
// microVM, and List reports a lease only while its jail is there. Remove the jail
// while the VMM is still running — or while billet merely could not TELL whether it
// is — and the guest becomes a job nothing can find, nothing can kill, and whose
// capacity is handed back to be sold to somebody else.
func TestTeardownStopsBeforeItDestroysAnything(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)

	// A pid file billet cannot read as a pid: "could not tell", which must stop
	// teardown exactly as a VMM that refuses to die does.
	if err := os.WriteFile(j.pidFile(), []byte("not a number"), 0o600); err != nil {
		t.Fatalf("stage a corrupt pid file: %v", err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("Destroy proceeded although it could not tell whether the vmm was running")
	}

	// THE THREE ASSERTIONS THAT MAKE THIS TEST ABOUT THE CODE. Without them it
	// passes against a teardown that reports the error and demolishes everything
	// anyway, which is what it did.
	if _, err := os.Stat(j.dir()); err != nil {
		t.Errorf("the jail was removed although the vmm was not stopped, so nothing can ever "+
			"stop it now and List no longer reports the lease: %v", err)
	}

	if got := h.disk.discards(); len(got) != 0 {
		t.Errorf("the root disk was discarded out from under a possibly-live guest: %v", got)
	}

	for _, r := range h.commands() {
		if len(r.args) >= 2 && r.args[0] == "link" && r.args[1] == "del" {
			t.Error("the guest's network was removed although the vmm was not stopped")
		}
	}
}

// AND THE LEASE IS STILL IN THE INVENTORY AFTERWARDS, which is the consequence the
// assertions above are really about.
func TestAMicroVMThatCouldNotBeStoppedStaysInTheInventory(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	if err := os.WriteFile(h.p.jailFor(theInstance).pidFile(), []byte("nonsense"), 0o600); err != nil {
		t.Fatalf("stage a corrupt pid file: %v", err)
	}

	//nolint:errcheck // the refusal itself is asserted by the test above
	_, _ = h.p.Destroy(t.Context(), theInstance)

	found, err := h.p.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(found) != 1 || found[0].Name != theInstance {
		t.Errorf("a microVM billet could not stop has disappeared from the inventory, so its "+
			"capacity will be resold: %+v", found)
	}
}

// LIST REPORTS AN ORDINARY, OWNED, RUNNING MICROVM.
//
// The other List cases are all about what it must NOT report — another deployment's,
// an unreadable marker, a fresh host. Without this one, a List that dropped every
// jail whose marker matches passes all of them: the headline failure mode of this
// backend, untested in the ordinary case.
func TestListReportsAnOwnedRunningMicroVM(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	found, err := h.p.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(found) != 1 {
		t.Fatalf("List reported %d microVMs, want the one that was just launched: %+v",
			len(found), found)
	}

	if found[0].Name != theInstance || found[0].ID != theInstance {
		t.Errorf("List reported %+v", found[0])
	}

	if !found[0].Running {
		t.Error("List reported a running microVM as not running, which makes the caller " +
			"destroy it")
	}
}

// A BINARY UPGRADE MUST NOT EMPTY THE INVENTORY.
//
// The jailer names its chroot after the RESOLVED --exec-file, and the reference host
// installs firecracker as a versioned filename behind a stable symlink so a version
// can be bumped and rolled back. Retarget the symlink, restart billet — which is
// documented, and which billet promises leaves running jobs running — and every
// guest started before the bump sits under the OLD directory. A List that read only
// the current one would return an inventory that is empty, short and error-free, and
// the control plane frees the capacity of every lease absent from it.
func TestAMicroVMSurvivesTheBinaryBeingUpgradedUnderIt(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	// The immediately preceding binary stored both fields in one file. Stage its
	// exact bytes rather than approximating them with the current writer.
	if err := os.WriteFile(h.p.lifecycleFile(theInstance),
		[]byte(testDeployment+"\n"+h.p.execName+"\n"), 0o600); err != nil {
		t.Fatalf("stage predecessor lifecycle authority: %v", err)
	}
	if err := os.Remove(h.p.lifecycleExecFile(theInstance)); err != nil {
		t.Fatalf("remove the sidecar the predecessor did not write: %v", err)
	}

	// The upgrade: a new versioned binary, the stable symlink retargeted, billet
	// restarted. The jail from before the bump stays where the old jailer put it.
	dir := filepath.Dir(h.p.cfg.BinaryPath)
	next := filepath.Join(dir, "firecracker-v1.17.0")

	if err := os.WriteFile(next, []byte("#!/bin/true\n"), 0o600); err != nil {
		t.Fatalf("stage the new binary: %v", err)
	}

	if err := os.Remove(h.p.cfg.BinaryPath); err != nil {
		t.Fatalf("clear the symlink: %v", err)
	}

	if err := os.Symlink(next, h.p.cfg.BinaryPath); err != nil {
		t.Fatalf("retarget the symlink: %v", err)
	}

	upgraded, err := New(testDeployment, h.p.cfg, h.disk,
		withRunner(h.record), withAPIAs(answeringAsAnyone))
	if err != nil {
		t.Fatalf("New after the upgrade: %v", err)
	}
	upgraded.procMountsPath = h.p.procMountsPath
	upgraded.procMountInfoPath, upgraded.cgroupNS = h.p.procMountInfoPath, h.p.cgroupNS
	upgraded.mountIDFn, upgraded.bootIDPath = h.p.mountIDFn, h.p.bootIDPath

	// THE VMM'S CGROUP IS WHERE THE OLD BINARY'S JAILER MADE IT, under the old executable's
	// name, and its pid file says nothing usable: only a stop through that cgroup ends it.
	old := filepath.Join(cgroupBaseOf(t, h), h.p.jailFor(theInstance).execName, theInstance)
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}

	for file, content := range map[string]string{"cgroup.events": "populated 1\n", "cgroup.kill": ""} {
		if err := os.WriteFile(filepath.Join(old, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(h.p.jailFor(theInstance).pidFile(), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// THE KERNEL EMPTIES A KILLED CGROUP AND LETS IT BE REMOVED ONCE EMPTY, which a directory
	// standing in for one does not.
	upgraded.cgroupKillFn = func(j jail) error {
		if err := upgraded.killCgroup(j); err != nil {
			return err
		}

		return os.WriteFile(filepath.Join(old, "cgroup.events"), []byte("populated 0\n"), 0o600)
	}

	removeAt := upgraded.removeCgroupAtFn
	upgraded.removeCgroupAtFn = func(root string, j jail) error {
		dir := filepath.Join(root, j.execName, j.id)
		for _, file := range []string{"cgroup.events", "cgroup.kill"} {
			if err := os.Remove(filepath.Join(dir, file)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}

		return removeAt(root, j)
	}

	if upgraded.execName != "firecracker-v1.17.0" {
		t.Fatalf("the upgraded provider resolved %q, so this case stages nothing",
			upgraded.execName)
	}

	found, err := upgraded.List(t.Context())
	if err != nil {
		t.Fatalf("List after the upgrade: %v", err)
	}

	if len(found) != 1 || found[0].Name != theInstance {
		t.Errorf("a microVM started before a binary upgrade vanished from the inventory, so "+
			"its capacity is handed back while the guest runs: %+v", found)
	}

	// AND IT IS STILL FINDABLE AND STILL DESTROYABLE, which is the half that stops
	// the guest becoming permanently unkillable.
	if _, ok, err := upgraded.Find(t.Context(), theInstance); err != nil || !ok {
		t.Errorf("Find after the upgrade: found=%v err=%v", ok, err)
	}

	if _, err := upgraded.Destroy(t.Context(), theInstance); err != nil {
		t.Errorf("Destroy after the upgrade: %v", err)
	}

	if _, err := os.Stat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the pre-upgrade jail survived its destroy: %v", err)
	}

	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the cgroup the old binary's jailer made survived its destroy: %v", err)
	}
}

// A JAIL LEFT BY AN EARLIER RUN IS REFUSED AND LEFT ALONE.
//
// Every other launch failure unwinds what the launch MADE. This one is a refusal to
// touch what was already there, so tearing it down would destroy the state of a
// microVM this launch never created — while the error still told the operator it had
// been left in place.
func TestARefusedRelaunchDoesNotDestroyTheJailItRefused(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)

	before := h.disk.discards()

	_, err := h.p.Launch(t.Context(), aSpec())
	if err == nil {
		t.Fatal("Launch reused a jail the jailer would have refused")
	}

	if !errors.Is(err, ErrJailExists) {
		t.Errorf("the refusal is not the one that says a jail is in the way: %v", err)
	}

	if _, statErr := os.Stat(j.dir()); statErr != nil {
		t.Errorf("the refused launch destroyed the previous microVM's jail: %v", statErr)
	}

	if got := h.disk.discards(); len(got) != len(before) {
		t.Errorf("the refused launch discarded the previous microVM's root disk: %v", got)
	}
}

// ANOTHER DEPLOYMENT'S MICROVM IS NOT THIS ONE'S TO DESTROY, checked at the layer
// that ACTS rather than only at the one that reports. Find already refuses to report
// one; without the same check here, Destroy would stop it, unlink it and discard its
// disk on the strength of a name.
func TestDestroyRefusesAnotherDeploymentsMicroVM(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	stranger, err := New(otherTestDeployment, h.p.cfg, &fakeDisk{device: "/dev/rbd1"})
	if err != nil {
		t.Fatalf("New for the second deployment: %v", err)
	}

	if _, err := stranger.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("a second billet on this machine destroyed the first's microVM")
	}

	if _, err := os.Stat(h.p.jailFor(theInstance).dir()); err != nil {
		t.Errorf("the first deployment's jail was removed by the second: %v", err)
	}
}

// A VMM THAT IGNORES SIGTERM IS KILLED, which is every jailed one: it is the init of
// its own pid namespace and has no SIGTERM handler, so the kernel drops the signal.
// A guest that will not go is holding a mapped block device open while its capacity
// stays charged.
func TestAVMMThatIgnoresSIGTERMIsKilled(t *testing.T) {
	requireProc(t)

	h := newHarness(t)

	var pid int

	h.onJailer = func(id string) {
		h.serveVMM(t, id)

		// TRAPS SIGTERM AND CARRIES ON, which is what a wedged VMM does.
		pid = standIn(t, id, true)

		if err := os.WriteFile(h.p.jailFor(id).pidFile(),
			[]byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
			t.Errorf("write the pid file: %v", err)
		}
	}

	if _, err := h.p.Launch(t.Context(), aSpec()); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if pid == 0 {
		t.Fatal("no stand-in vmm was started")
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	owns, err := pidIsVMM(pid, theInstance)
	if err != nil {
		t.Fatalf("pidIsVMM after Destroy: %v", err)
	}

	if owns {
		t.Error("a vmm that ignores SIGTERM survived Destroy, so it is still holding its " +
			"root disk open while the capacity has been handed back")
	}
}

// A PID BILLET CANNOT VERIFY IS NEVER SIGNALLED. Killing on "could not tell" is the
// act process.go refuses by name: sending a signal, as root, to a number nothing ties
// to this jail, on a machine where the kernel has long since reused it.
func TestAPidBilletCannotVerifyIsNeverKilled(t *testing.T) {
	requireProc(t)

	h := newHarness(t, withPidOwner(func(int, string) (bool, error) {
		// The shape a permission error on /proc takes: not "gone", not "still
		// ours", but "billet does not know".
		return false, errors.New("cannot tell whether this pid is still the microVM")
	}))

	var pid int

	h.onJailer = func(id string) {
		h.serveVMM(t, id)

		// Traps SIGTERM, so the only thing that could end it is a SIGKILL — which
		// is exactly what must NOT be sent.
		pid = standIn(t, id, true)

		if err := os.WriteFile(h.p.jailFor(id).pidFile(),
			[]byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
			t.Errorf("write the pid file: %v", err)
		}
	}

	if _, err := h.p.Launch(t.Context(), aSpec()); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("Destroy reported success although it could not verify the vmm's pid")
	}

	// THE PROCESS IS STILL THERE. Checked against /proc rather than through the
	// seam this test replaced, or it would be asserting its own stub.
	raw, err := os.ReadFile(procCmdline(pid))
	if err != nil {
		t.Fatalf("billet killed a pid it could not verify: %v", err)
	}

	if !strings.Contains(string(raw), theInstance) {
		t.Errorf("the stand-in vmm is gone or was replaced: %q", raw)
	}
}

func TestStopVMMRechecksCancellationBeforeItsFirstSignal(t *testing.T) {
	requireProc(t)

	h := newHarness(t)
	j := h.p.jailFor(theInstance)
	if err := h.p.claim(j); err != nil {
		t.Fatalf("claim the stand-in jail: %v", err)
	}

	pid := standIn(t, theInstance, false)
	if err := os.MkdirAll(filepath.Dir(j.pidFile()), 0o700); err != nil {
		t.Fatalf("make the pid directory: %v", err)
	}
	if err := os.WriteFile(j.pidFile(), []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		t.Fatalf("write the pid file: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := h.p.stopVMM(ctx, j, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopVMM error = %v, want context cancellation", err)
	}
	if owns, err := pidIsVMM(pid, theInstance); err != nil || !owns {
		t.Fatalf("canceled stopVMM signalled the live process: owns=%v err=%v", owns, err)
	}
}

func TestStopVMMRechecksCancellationBeforeSIGKILL(t *testing.T) {
	requireProc(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var checks int
	h := newHarness(t, withPidOwner(func(pid int, jailID string) (bool, error) {
		checks++
		owns, err := pidIsVMM(pid, jailID)
		if checks == 2 {
			cancel()
		}

		return owns, err
	}))
	j := h.p.jailFor(theInstance)
	if err := h.p.claim(j); err != nil {
		t.Fatalf("claim the stand-in jail: %v", err)
	}

	pid := standIn(t, theInstance, true)
	if err := os.MkdirAll(filepath.Dir(j.pidFile()), 0o700); err != nil {
		t.Fatalf("make the pid directory: %v", err)
	}
	if err := os.WriteFile(j.pidFile(), []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		t.Fatalf("write the pid file: %v", err)
	}

	if err := h.p.stopVMM(ctx, j, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("stopVMM error = %v, want cancellation before SIGKILL", err)
	}
	if checks != 2 {
		t.Fatalf("pid ownership checks = %d, want the pid file's and the one with the handle held",
			checks)
	}
	if owns, err := pidIsVMM(pid, theInstance); err != nil || !owns {
		t.Fatalf("canceled stopVMM killed the live process: owns=%v err=%v", owns, err)
	}
}

// THE GUEST KERNEL IS NOT HANDED TO THE ACCOUNT THE VMM RUNS AS.
//
// It is placed as a HARD LINK, so it is the same inode as the operator's only copy on
// the host — chowning the name inside the jail chowns that file. Every VMM on the
// machine could then chmod and rewrite the kernel every later microVM boots, without
// ever leaving the chroot, because the link is inside it.
//
// THE FAKE WALKS THE TREE, WHICH IS THE WHOLE POINT OF THIS VERSION. The first one
// recorded the PATH chown was called with and asserted it was the chroot rather than
// the jail — on the premise that the kernel lived above the chroot. It does not: the
// VMM opens it by a path under its own root, so narrowing the argument protected the
// owner marker and left the kernel exactly as exposed. A fake that models the
// argument agrees with whatever billet passes; one that models the WALK cannot.
func TestTheGuestKernelIsNotGivenToTheJailedAccount(t *testing.T) {
	t.Parallel()

	var chowned []string

	h := newHarness(t, withPrivileged(
		func(path, _ string, _, _ int) error {
			return os.WriteFile(path, []byte("device node"), 0o600)
		},
		func(root string, _, _ int) error {
			return filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
				if err != nil {
					return err
				}

				chowned = append(chowned, path)

				return nil
			})
		},
	))

	h.launch(t)

	j := h.p.jailFor(theInstance)

	for _, path := range chowned {
		if path == j.kernelPath() {
			t.Errorf("the guest kernel was chowned, which chowns the operator's only copy on "+
				"the host: %s", path)
		}

		if path == j.ownerFile() {
			t.Errorf("the owner marker was chowned; it is the fact List and Find trust when "+
				"they decide whose microVM a jail holds: %s", path)
		}
	}

	// AND THE CHROOT ITSELF WAS, or the VMM cannot write its log or bind its socket.
	if len(chowned) == 0 || chowned[0] != j.root() {
		t.Errorf("the chroot was not given to the jailed account: %v", chowned)
	}
}

// A LEASE CANNOT ACQUIRE A SECOND JAIL ACROSS A BINARY UPGRADE.
//
// The claim's Mkdir is atomic and settles a race between two launches — but only
// within the CURRENT exec directory. After a version bump, a jail left under the old
// binary's directory by a failed teardown would not block a relaunch of the same
// lease, and the lease would then own two jails sharing one clone name and one
// device: Find and Destroy act on whichever sorts first, so a Destroy can delete the
// live guest's tap while stopping the stale jail's nothing, and List reports the id
// twice.
func TestALeaseCannotHoldTwoJailsAcrossAnUpgrade(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	// The upgrade: the stable symlink retargeted, billet restarted. The existing
	// jail stays where the old jailer put it.
	dir := filepath.Dir(h.p.cfg.BinaryPath)
	next := filepath.Join(dir, "firecracker-v1.17.0")

	if err := os.WriteFile(next, []byte("#!/bin/true\n"), 0o600); err != nil {
		t.Fatalf("stage the new binary: %v", err)
	}

	if err := os.Remove(h.p.cfg.BinaryPath); err != nil {
		t.Fatalf("clear the symlink: %v", err)
	}

	if err := os.Symlink(next, h.p.cfg.BinaryPath); err != nil {
		t.Fatalf("retarget the symlink: %v", err)
	}

	upgraded, err := New(testDeployment, h.p.cfg, h.disk, withRunner(h.record))
	if err != nil {
		t.Fatalf("New after the upgrade: %v", err)
	}

	if upgraded.execName == h.p.execName {
		t.Fatal("the upgraded provider resolved the same name, so this case stages nothing")
	}

	err = upgraded.claim(upgraded.jailFor(theInstance))
	if err == nil {
		t.Fatal("a lease with a jail under the old binary's directory was given a second one")
	}

	if !errors.Is(err, ErrJailExists) {
		t.Errorf("the refusal is not the one that says a jail is in the way: %v", err)
	}

	// AND IT NAMES THE ONE THAT IS ACTUALLY THERE, which is under the OTHER
	// directory — an operator told to look in the new one finds nothing.
	if !strings.Contains(err.Error(), h.p.execName) {
		t.Errorf("the error does not name the jail that exists: %v", err)
	}
}

// A CRASH BETWEEN CLONING AND CLAIMING WOULD LEAVE A DISK NOTHING CAN ATTRIBUTE, so
// the jail is claimed FIRST. This asserts the ordering by the only observable it
// has: when the clone fails, the jail already existed and was cleaned up.
func TestTheJailIsClaimedBeforeTheDiskIsCloned(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	var existedAtCloneTime bool

	j := h.p.jailFor(theInstance)
	h.disk.onClone = func() {
		_, err := os.Stat(j.dir())
		existedAtCloneTime = err == nil
	}

	h.disk.cloneErr = errors.New("the cluster refused")

	if _, err := h.p.Launch(t.Context(), aSpec()); err == nil {
		t.Fatal("Launch continued without a root disk")
	}

	if !existedAtCloneTime {
		t.Error("the root disk was cloned before the jail existed, so a crash in between " +
			"leaves a mapped device and a pool image that nothing on this host can name")
	}

	// AND THE JAIL DOES NOT SURVIVE A CLONE THAT FAILED, or the lease could never
	// be launched again.
	if _, err := os.Stat(j.dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the jail outlived a failed clone: %v", err)
	}
	if _, err := os.Stat(h.p.lifecycleFile(theInstance)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the failed clone left its lifecycle permanently reserved: %v", err)
	}
}

// TWO CONCURRENT LAUNCHES OF ONE LEASE: ONE WINS.
//
// A stat-then-mkdir pair lets both pass the check, because MkdirAll tolerates an
// existing directory — and the race then surfaces later and messily, inside the
// jailer, as a refusal about /dev/net/tun.
func TestOnlyOneLaunchCanClaimALease(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	j := h.p.jailFor(theInstance)

	if err := h.p.claim(j); err != nil {
		t.Fatalf("the first claim: %v", err)
	}

	err := h.p.claim(j)
	if err == nil {
		t.Fatal("two launches both claimed one lease")
	}

	if !errors.Is(err, ErrJailExists) {
		t.Errorf("the second claim failed for the wrong reason: %v", err)
	}

	if !strings.Contains(err.Error(), j.dir()) {
		t.Errorf("the error does not name what is in the way: %v", err)
	}
}

// recordedVMM stands in for a jailed VMM and the pidfd on it: it logs every ownership
// check, handle open, signal and close in the order they happened and, like a
// pid-namespace init with no handler, dies only on SIGKILL.
type recordedVMM struct {
	mu     sync.Mutex
	events []string
	dead   bool
}

func (v *recordedVMM) record(event string) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.events = append(v.events, event)
}

func (v *recordedVMM) signal(sig syscall.Signal) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.events = append(v.events, "signal "+sig.String())
	if sig == syscall.SIGKILL {
		v.dead = true
	}

	return nil
}

func (v *recordedVMM) close() { v.record("close") }

func (v *recordedVMM) state() ([]string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()

	return append([]string(nil), v.events...), v.dead
}

// withRecordedVMM replaces the process seams with one VMM that is alive until it is
// sent SIGKILL; owner answers each ownership check, numbered from one.
func withRecordedVMM(h *harness, owner func(check int, dead bool) (bool, error)) *recordedVMM {
	vmm := &recordedVMM{}
	var checks atomic.Int32

	h.p.openHandle = func(int) (signaller, bool, error) {
		vmm.record("open")

		return vmm, true, nil
	}
	h.p.pidOwner = func(_ int, jailID string) (bool, error) {
		if jailID != theInstance {
			return false, nil
		}
		vmm.record("owner")
		_, dead := vmm.state()

		return owner(int(checks.Add(1)), dead)
	}

	return vmm
}

// A JAILED VMM IS SENT SIGKILL AND NOTHING ELSE, and Destroy still waits for proof it
// is gone. The jailer runs every VMM as the init of its own pid namespace, where a
// SIGTERM from the host is dropped (measured 2026-09-30, Firecracker v1.16.1), so a
// SIGTERM first only spends the whole exit wait on every destroy. The ownership check
// that gates the kill must come after the handle is open: before it, the VMM could
// exit and the handle be taken on whatever process inherited its number.
func TestDestroySendsAJailedVMMSIGKILLAlone(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	vmm := withRecordedVMM(h, func(_ int, dead bool) (bool, error) { return !dead, nil })

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	events, _ := vmm.state()
	want := []string{"owner", "open", "owner", "signal killed", "owner", "close"}
	if !slices.Equal(events, want) {
		t.Errorf("stopping the jailed vmm did %q, want %q: one proof, the handle, a proof "+
			"with it held, SIGKILL alone, and a proof it is gone", events, want)
	}
	if _, err := os.Stat(h.p.jailFor(theInstance).dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the jail survived the destroy: %v", err)
	}
}

// THE SECOND PROOF, TAKEN WITH THE HANDLE HELD, GATES THE KILL. A check that cannot
// answer there stops teardown with nothing signalled and nothing removed.
func TestAnUnanswerableCheckWithTheHandleHeldKillsNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.launch(t)

	vmm := withRecordedVMM(h, func(check int, dead bool) (bool, error) {
		if check == 2 {
			return false, errors.New("cannot tell whether this pid is still the microVM")
		}

		return !dead, nil
	})

	if _, err := h.p.Destroy(t.Context(), theInstance); err == nil {
		t.Fatal("Destroy reported success although it could not verify the vmm's pid")
	}

	events, _ := vmm.state()
	if want := []string{"owner", "open", "owner", "close"}; !slices.Equal(events, want) {
		t.Errorf("stopping a vmm billet could not verify did %q, want %q", events, want)
	}
	if _, err := os.Stat(h.p.jailFor(theInstance).dir()); err != nil {
		t.Errorf("the jail was removed although the vmm was not stopped: %v", err)
	}
	if got := h.disk.discards(); len(got) != 0 {
		t.Errorf("the root disk was discarded out from under a possibly-live guest: %v", got)
	}
}

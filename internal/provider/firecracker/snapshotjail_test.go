package firecracker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
)

// publish writes a snapshot as billet publishes one, and returns its directory.
func publish(t *testing.T, h *harness, name string, mode os.FileMode) string {
	t.Helper()

	dir := filepath.Join(h.p.snapshotsDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("make the snapshot directory: %v", err)
	}

	for _, file := range []string{snapshotStateFile, snapshotMemoryFile} {
		path := filepath.Join(dir, file)
		if err := os.WriteFile(path, []byte("captured "+file), 0o600); err != nil {
			t.Fatalf("write %s: %v", file, err)
		}

		// CHMOD, because WriteFile's mode goes through the umask.
		if err := os.Chmod(path, mode); err != nil {
			t.Fatalf("chmod %s: %v", file, err)
		}
	}

	writeCompatibility(t, h, dir, func(*compatibility) {})

	return dir
}

// writeCompatibility publishes the record a capture on this harness's host would
// have written, changed by edit, read-only as billet publishes one, and answers the
// evidence a capture that published exactly that record would have answered.
//
// THE FINGERPRINT IS WORKED OUT AFTER THE EDIT unless the edit names one, so a record
// edited to describe another host is the record a capture there would have written,
// and a test of a record whose fingerprint lies says so by setting it.
func writeCompatibility(
	t *testing.T, h *harness, dir string, edit func(*compatibility),
) provider.SnapshotEvidence {
	t.Helper()

	record, encoded := h.stagedRecord(t, edit)

	path := filepath.Join(dir, compatibilityFile)
	if err := os.Chmod(path, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("make the compatibility record writable again: %v", err)
	}

	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatalf("write the compatibility record: %v", err)
	}

	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatalf("chmod the compatibility record: %v", err)
	}

	return record.evidence(recordDigest(encoded))
}

// stagedRecord is the record publish stages, changed by edit, and its bytes.
func (h *harness) stagedRecord(t *testing.T, edit func(*compatibility)) (compatibility, []byte) {
	t.Helper()

	guest, err := h.p.digests.of(h.p.cfg.KernelImage)
	if err != nil {
		t.Fatalf("digest the stub kernel: %v", err)
	}

	record, err := h.p.hostCompatibility(guest)
	if err != nil {
		t.Fatalf("describe the harness host: %v", err)
	}

	record.VCPUs, record.Memory = aRestoreSpec().VCPU, int64(aRestoreSpec().Memory)
	record.Image, record.Disk = aRestoreSpec().Image, testGoldenDisk
	record.Deployment, record.Builder, record.Scope = h.p.owner, theBuilder, theScope
	record.DriveSlots = provider.MaxVolumes
	record.StateDigest = digestOf("captured " + snapshotStateFile)
	record.MemoryDigest = digestOf("captured " + snapshotMemoryFile)

	edit(&record)

	if record.Fingerprint == "" {
		record.Fingerprint = record.fingerprint()
	}

	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}

	return record, encoded
}

// theBuilder is the lease whose capture every staged snapshot is: another lease than
// theLease, which a restore runs as, so a restored microVM captured again publishes
// a disk of its own.
const theBuilder = "4c1f0e3a9b2d48f6a7e5c3b1d9f2e8a0"

// theScope is the scope every capture and staged snapshot is for.
const theScope = "repository:acme/app"

// testGoldenDisk is the system disk every staged snapshot names.
const testGoldenDisk = goldenDiskPrefix + theBuilder + "@" + fakeGeneration

// capturedDisk is the system disk a capture of theInstance publishes.
const capturedDisk = goldenDiskPrefix + theLease + "@" + fakeGeneration

// capturedEvidence is what a capture of theInstance on this harness answers, worked
// out from what the fake VMM writes, who captured it and this host, with the record's
// digest taken from the record the capture published as gold-1: that it answers the
// digest of exactly those bytes is what is being asserted.
func (h *harness) capturedEvidence(t *testing.T) provider.SnapshotEvidence {
	t.Helper()

	guest, err := h.p.digests.of(h.p.cfg.KernelImage)
	if err != nil {
		t.Fatalf("digest the stub kernel: %v", err)
	}

	host, err := h.p.hostCompatibility(guest)
	if err != nil {
		t.Fatalf("describe the harness host: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(h.p.snapshotsDir(), "gold-1", compatibilityFile))
	if err != nil {
		t.Fatalf("read the published record: %v", err)
	}

	return provider.SnapshotEvidence{
		Deployment: h.p.owner, Builder: theLease, Scope: theScope, Disk: capturedDisk,
		Fingerprint: host.fingerprint(), Record: recordDigest(raw),
		State:  digestOf("written by the VMM at /" + captureStateFile),
		Memory: digestOf("written by the VMM at /" + captureMemoryFile),
	}
}

// digestOf is the digest a capture records for a file holding content.
func digestOf(content string) string {
	sum := sha256.Sum256([]byte(content))

	return "sha256:" + hex.EncodeToString(sum[:])
}

// theEvidence is what a capture on this harness would have answered for a snapshot
// publish wrote, worked out from the record publish stages rather than read from the
// record a restore is checked against.
func (h *harness) theEvidence(t *testing.T) provider.SnapshotEvidence {
	t.Helper()

	record, encoded := h.stagedRecord(t, func(*compatibility) {})

	return record.evidence(recordDigest(encoded))
}

// aRestoreSpec is a restore that should succeed: a launch's spec with the disk size
// the snapshot already has.
func aRestoreSpec() provider.Spec {
	spec := aSpec()
	spec.Disk = 0

	return spec
}

// restoreWith runs Restore against a fake VMM, expecting theEvidence, and returns it.
func (h *harness) restoreWith(t *testing.T, snapshot string) (*provider.Instance, *fakeVMM, error) {
	t.Helper()

	return h.restoreExpecting(t, snapshot, h.theEvidence(t))
}

// restoreExpecting runs Restore against a fake VMM, expecting want, and returns it.
func (h *harness) restoreExpecting(
	t *testing.T, snapshot string, want provider.SnapshotEvidence,
) (*provider.Instance, *fakeVMM, error) {
	t.Helper()

	var vmm *fakeVMM

	h.mu.Lock()
	h.onJailer = func(id string) { vmm = h.serveVMM(t, id) }
	h.mu.Unlock()

	inst, err := h.p.Restore(t.Context(), aRestoreSpec(), snapshot, want)

	return inst, vmm, err
}

// A RESTORE LEAVES THE GUEST'S CLOCK TO ITS BARRIER: a load that advanced it would fire
// every timer that came due on the golden's identity, before the fork was made unique
// (#938), so neither machine asks the load to.
func TestARestoreLeavesTheClockToItsBarrier(t *testing.T) {
	t.Parallel()

	for _, goarch := range []string{"amd64", "arm64"} {
		h := newHarness(t)
		h.p.goarch = goarch
		publish(t, h, "gold-1", 0o444)

		_, vmm, err := h.restoreWith(t, "gold-1")
		if err != nil {
			t.Fatalf("Restore on %s: %v", goarch, err)
		}

		load, sent := vmm.bodyPut("/snapshot/load")
		if !sent {
			t.Fatalf("on %s no snapshot was loaded", goarch)
		}

		if value, named := load["clock_realtime"]; named {
			t.Errorf("on %s the load names clock_realtime (%v), want it left to the barrier", goarch, value)
		}
	}
}

// A RESTORE LOADS THE SNAPSHOT IT LINKED, AND BOOTS NOTHING. Every resource a cold
// boot configures is in the snapshot already, and Firecracker refuses most of them
// once one is loaded, so a restore that configured a machine first would be a boot
// with a snapshot on the side.
func TestARestoreLoadsTheLinkedSnapshotAndConfiguresNoMachine(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	src := publish(t, h, "gold-1", 0o444)

	inst, vmm, err := h.restoreWith(t, "gold-1")
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if !inst.Running {
		t.Error("Restore reported an instance that is not running")
	}

	if got, want := vmm.calls(), []string{"PUT /snapshot/load", "PUT /mmds", "PATCH /vm"}; !slices.Equal(got, want) {
		t.Fatalf("calls %v, want %v: a restore configures and starts nothing itself", got, want)
	}

	load, _ := vmm.bodyPut("/snapshot/load")
	if load["snapshot_path"] != "/snapshot.state" {
		t.Errorf("snapshot_path = %v, want /snapshot.state inside the chroot", load["snapshot_path"])
	}

	if mem := field[map[string]any](t, load, "mem_backend"); mem["backend_path"] != "/snapshot.mem" {
		t.Errorf("mem_backend = %v, want /snapshot.mem inside the chroot", mem)
	}

	// THE LINK IS THE PUBLISHED FILE, never a copy and never a chowned one.
	j := h.p.jailFor(theInstance)
	for _, file := range []string{snapshotStateFile, snapshotMemoryFile} {
		published, err := os.Lstat(filepath.Join(src, file))
		if err != nil {
			t.Fatalf("stat the published %s: %v", file, err)
		}

		linked, err := os.Lstat(filepath.Join(j.root(), file))
		if err != nil {
			t.Fatalf("the jail has no %s: %v", file, err)
		}

		if !os.SameFile(published, linked) {
			t.Errorf("%s in the jail is not the published file", file)
		}

		if linked.Mode().Perm() != 0o444 {
			t.Errorf("%s in the jail has mode %04o, want 0444", file, linked.Mode().Perm())
		}
	}

	// AND NEVER CHOWNED: the chroot is handed to the jail's account, the links in
	// it are not, so the account the VMM runs as never owns the file every fork maps.
	chowned := h.chownedPaths()
	if !slices.Contains(chowned, j.root()) {
		t.Errorf("the chroot was never chowned (chowned %v), so this test cannot tell", chowned)
	}

	for _, path := range chowned {
		if strings.HasPrefix(filepath.Base(path), "snapshot.") {
			t.Errorf("%s was chowned, handing the published inode to the jail's account", path)
		}
	}

	// AND THE CREDENTIAL REACHED THE GUEST THE WAY A LAUNCH'S DOES: through MMDS,
	// never through argv.
	md, _ := vmm.bodyPut("/mmds")
	if encoded, err := json.Marshal(md); err != nil || !strings.Contains(string(encoded), theCredential) {
		t.Error("the lease's registration was not in the restored guest's metadata")
	}

	if strings.Contains(h.everyArgument(), theCredential) {
		t.Error("the registration appeared in a command line")
	}
}

// A SNAPSHOT SOMEONE ELSE COULD WRITE IS NOT RESTORED. Every fork of a golden maps
// the one file, so a writable one is a golden any of them could rewrite for all the
// rest.
func TestARestoreRefusesASnapshotThatIsNotReadOnly(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o644)

	_, _, err := h.restoreWith(t, "gold-1")
	if !errors.Is(err, errSnapshotNotPublished) {
		t.Fatalf("Restore = %v, want errSnapshotNotPublished", err)
	}

	if !strings.Contains(err.Error(), "mode 0644") {
		t.Errorf("the refusal does not say what was wrong with the file: %v", err)
	}

	// AND NOTHING IS LEFT: no VMM started, the jail gone, the clone discarded.
	if h.ranWith("--id") {
		t.Error("a VMM was started for a snapshot that was refused")
	}

	if _, statErr := os.Stat(h.p.jailFor(theInstance).dir()); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("the refused restore left its jail: %v", statErr)
	}

	if !slices.Contains(h.disk.discards(), theInstance) {
		t.Errorf("the refused restore's root clone was not discarded: %v", h.disk.discards())
	}

	assertNoTapDeleted(t, h)
}

// assertNoTapDeleted fails if billet deleted a network device. A restore refused
// before its tap existed made none, so a device under the claimed name is not its own.
func assertNoTapDeleted(t *testing.T, h *harness) {
	t.Helper()

	// ITS OWN TAP UNDER ITS PENDING NAME is the one device it may delete: one it made.
	made := map[string]bool{}

	for _, run := range h.commands() {
		if run.bin == ipBinary && len(run.args) > 3 && run.args[0] == "tuntap" && run.args[1] == "add" &&
			strings.HasPrefix(run.args[3], config.TapPendingPrefix) {
			made[run.args[3]] = true
		}

		if run.bin == ipBinary && slices.Contains(run.args, "del") && !made[run.args[len(run.args)-1]] {
			t.Errorf("a refused restore deleted a network device it never made: %s %v", run.bin, run.args)
		}
	}
}

// A SYMLINK IS NOT A PUBLISHED SNAPSHOT, whatever it points at.
func TestARestoreRefusesASnapshotThatIsALink(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	dir := publish(t, h, "gold-1", 0o444)

	elsewhere := filepath.Join(t.TempDir(), "mem")
	if err := os.WriteFile(elsewhere, []byte("x"), 0o444); err != nil {
		t.Fatal(err)
	}

	mem := filepath.Join(dir, snapshotMemoryFile)
	if err := os.Remove(mem); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(elsewhere, mem); err != nil {
		t.Fatal(err)
	}

	if _, _, err := h.restoreWith(t, "gold-1"); !errors.Is(err, errSnapshotNotPublished) {
		t.Fatalf("Restore of a symlinked memory file = %v, want errSnapshotNotPublished", err)
	}

	// THE STATE FILE WAS ALREADY LINKED when the memory was refused, so this is the
	// partial placement: everything still goes.
	if _, statErr := os.Stat(h.p.jailFor(theInstance).dir()); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("the partly placed restore left its jail: %v", statErr)
	}

	if !slices.Contains(h.disk.discards(), theInstance) {
		t.Errorf("the partly placed restore's root clone was not discarded: %v", h.disk.discards())
	}

	assertNoTapDeleted(t, h)
}

// A SNAPSHOT DIRECTORY THAT IS A SYMLINK IS NOT ONE, even to a directory that holds
// a perfectly published snapshot.
func TestARestoreRefusesASnapshotDirectoryThatIsALink(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	target := publish(t, h, "gold-real", 0o444)

	if err := os.Symlink(target, filepath.Join(h.p.snapshotsDir(), "gold-1")); err != nil {
		t.Fatal(err)
	}

	_, _, err := h.restoreWith(t, "gold-1")
	if !errors.Is(err, errSnapshotNotPublished) || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("Restore through a symlinked snapshot directory = %v, want refusal as a symlink", err)
	}
}

// NOR ONE SOMEONE ELSE COULD WRITE: they could rename a different file into place
// between billet judging the snapshot and linking it.
func TestARestoreRefusesASnapshotDirectoryOthersCanWrite(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	dir := publish(t, h, "gold-1", 0o444)

	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}

	_, _, err := h.restoreWith(t, "gold-1")
	if !errors.Is(err, errSnapshotNotPublished) || !strings.Contains(err.Error(), "mode 0777") {
		t.Fatalf("Restore from a world-writable snapshot directory = %v, want refusal naming its mode", err)
	}
}

// COULD NOT TELL IS NOT "NOT PUBLISHED". A directory billet cannot read says nothing
// about whether the snapshot is there, so it is not reported as absent.
func TestARestoreThatCannotReadTheSnapshotDoesNotCallItUnpublished(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-0000 directory, so the inspection cannot be made to fail here")
	}

	h := newHarness(t)
	dir := publish(t, h, "gold-1", 0o444)

	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Errorf("make the directory removable again: %v", err)
		}
	})

	_, _, err := h.restoreWith(t, "gold-1")
	if err == nil {
		t.Fatal("Restore of an unreadable snapshot succeeded")
	}

	if errors.Is(err, errSnapshotNotPublished) {
		t.Errorf("an inspection that could not answer was reported as an unpublished snapshot: %v", err)
	}

	if !strings.Contains(err.Error(), "could not tell") {
		t.Errorf("the error does not say billet could not tell: %v", err)
	}
}

// A NAME THAT IS A PATH IS NOT A SNAPSHOT NAME. The name is joined under the
// snapshots directory, so `..` would reach whatever sits beside it. Each case
// publishes a valid snapshot exactly where the name would lead, so the name check is
// the only thing that can refuse it.
func TestARestoreRefusesASnapshotNameThatIsAPath(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"../gold-1", "a/b", ".hidden"} {
		h := newHarness(t)
		publish(t, h, name, 0o444)

		if _, _, err := h.restoreWith(t, name); !errors.Is(err, errSnapshotNotPublished) {
			t.Errorf("Restore(%q) = %v, want errSnapshotNotPublished", name, err)
		} else if !strings.Contains(err.Error(), "is not a plain snapshot name") {
			t.Errorf("Restore(%q) was refused for another reason: %v", name, err)
		}
	}
}

// A RESTORE NEVER GROWS THE DISK, because the restored kernel has the filesystem
// mounted at the size it was captured at.
func TestARestoreRefusesToGrowTheRootDisk(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	spec := aRestoreSpec()
	spec.Disk = aSpec().Disk

	if _, err := h.p.Restore(t.Context(), spec, "gold-1", h.theEvidence(t)); err == nil ||
		!strings.Contains(err.Error(), "keeps the size the snapshot was taken at") {
		t.Fatalf("Restore with a disk size = %v, want the refusal", err)
	}

	if len(h.commands()) != 0 {
		t.Errorf("a refused restore ran %v", h.commands())
	}
}

// A LINK TO A VALID SNAPSHOT IS STILL NOT ONE. Whatever it points at today, a
// symlink is a name someone could repoint, so it is refused as itself rather than
// judged by its target.
func TestAPublishedFileIsNeverJudgedThroughASymlink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	target := filepath.Join(dir, "real.mem")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(target, 0o444); err != nil {
		t.Fatal(err)
	}

	if err := checkPublished(target); err != nil {
		t.Fatalf("the target itself must pass, or this test proves nothing: %v", err)
	}

	link := filepath.Join(dir, "snapshot.mem")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	err := checkPublished(link)
	if !errors.Is(err, errSnapshotNotPublished) || !strings.Contains(err.Error(), "is a symlink") {
		t.Fatalf("checkPublished(symlink to a valid file) = %v, want refusal as a symlink", err)
	}
}

// NOR IS A DIRECTORY with the right mode and owner.
func TestAPublishedFileMustBeARegularFile(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "snapshot.mem")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(dir, 0o444); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Errorf("make the directory removable again: %v", err)
		}
	})

	err := checkPublished(dir)
	if !errors.Is(err, errSnapshotNotPublished) || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("checkPublished(a 0444 directory) = %v, want refusal as not a regular file", err)
	}
}

// A LAUNCH THAT FAILS BEFORE ITS TAP EXISTS DELETES NO DEVICE, whichever step it
// failed at: the clone or the filesystem growth (placing a snapshot is
// TestARestoreRefusesASnapshotThatIsNotReadOnly). The name was claimed, not made, so
// a device carrying it is someone else's.
func TestAFailureBeforeTheTapExistsDeletesNoDevice(t *testing.T) {
	t.Parallel()

	t.Run("clone", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		h.putDevice("bt-0", -1)
		h.disk.cloneErr = errors.New("rbd: cluster unavailable")

		if _, err := h.p.Launch(t.Context(), aSpec()); err == nil {
			t.Fatal("Launch succeeded although the clone failed")
		}

		assertNoTapDeleted(t, h)
	})

	t.Run("growth", func(t *testing.T) {
		t.Parallel()

		h := newHarness(t)
		h.putDevice("bt-0", -1)
		h.refuse = func(bin string, _ []string) error {
			if bin == resize2fsBinary {
				return errors.New("bad ext4 superblock")
			}

			return nil
		}

		if _, err := h.p.Launch(t.Context(), aSpec()); err == nil {
			t.Fatal("Launch succeeded although the filesystem could not be grown")
		}

		assertNoTapDeleted(t, h)
	})
}

// AND A RETRY DOES NOT DELETE IT EITHER. A refused restore whose discard also fails
// keeps its jail for a later Destroy, and Destroy asks the kernel whose the device
// under the name is: one billet never made is left, and its name kept; with no device
// there, the name goes back.
func TestARefusedRestoreWhoseDiscardFailsLeavesNoTapForDestroy(t *testing.T) {
	t.Parallel()

	for _, foreign := range []bool{true, false} {
		t.Run(map[bool]string{true: "a device someone else made", false: "no device"}[foreign], func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			if foreign {
				h.putDevice("bt-0", 1000)
			}

			publish(t, h, "gold-1", 0o644) // refused: not read-only
			h.disk.discardErr = errors.New("rbd: cluster unavailable")

			if _, _, err := h.restoreWith(t, "gold-1"); err == nil {
				t.Fatal("Restore of a writable snapshot succeeded")
			}

			assertNoTapDeleted(t, h)

			h.disk.discardErr = nil

			if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
				t.Fatalf("the retried Destroy: %v", err)
			}

			assertNoTapDeleted(t, h)

			_, err := os.Stat(filepath.Join(h.p.claimsDir("taps"), "bt-0"))
			if foreign && err != nil {
				t.Errorf("the name of a device billet did not make went back to the pool: %v", err)
			}

			if !foreign && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the retried Destroy kept the name of a device nobody made: %v", err)
			}
		})
	}
}

// THE GUEST THE STATE FILE LOADS IS CHECKED BEFORE IT RESUMES. A capture's state is
// what its VMM wrote, and Firecracker restores the vCPUs it says, so a snapshot whose
// record is honest and whose state claims more vCPUs is refused while still paused.
func TestARestoreRefusesALoadedGuestLargerThanItWasAdmittedFor(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)

	var vmm *fakeVMM

	h.mu.Lock()
	h.onJailer = func(id string) {
		vmm = h.serveVMM(t, id)

		vmm.mu.Lock()
		vmm.vcpus = 8
		vmm.mu.Unlock()
	}
	h.mu.Unlock()

	_, err := h.p.Restore(t.Context(), aRestoreSpec(), "gold-1", h.theEvidence(t))
	if !errors.Is(err, errNotRestorable) {
		t.Fatalf("Restore of a guest larger than admitted = %v, want errNotRestorable", err)
	}

	if vmm == nil {
		t.Fatal("no VMM was started, so this tests nothing")
	}

	for _, call := range vmm.calls() {
		if strings.Contains(call, "/mmds") || strings.Contains(call, "PATCH /vm") {
			t.Errorf("a guest larger than admitted was given metadata or resumed: %s", call)
		}
	}
}

// restoreEvidence is e as a restore compares it, without the components a capture answers
// beside it (#1230), which a test compares by value.
func restoreEvidence(e provider.SnapshotEvidence) provider.SnapshotEvidence {
	e.Components = nil

	return e
}

// carriesNothing reports whether e names, as a capture whose generation billet installed
// nothing into does, an empty list of components: recorded, and none.
func carriesNothing(e provider.SnapshotEvidence) bool {
	return e.Components != nil && len(*e.Components) == 0
}

// carries reports whether e names exactly names of components.
func carries(e provider.SnapshotEvidence, names ...string) bool {
	return e.Components != nil && slices.Equal(*e.Components, names)
}

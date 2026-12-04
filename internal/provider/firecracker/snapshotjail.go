package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/regularfile"
)

// The files of a published snapshot, under its own directory and inside a jail.
const (
	snapshotStateFile  = "snapshot.state"
	snapshotMemoryFile = "snapshot.mem"
)

// snapshotsDir is where the snapshots this node may restore are published.
//
// BESIDE THE JAILS, ON THEIR FILESYSTEM, so a restore can hard-link a snapshot into
// a jail rather than copy it: a copy writes the guest's whole memory again for every
// workspace and gives up the page cache the forks share (measured: ten forks were
// 227 MiB PSS together because they map one file). And its name holds no
// "firecracker", so execDirs never takes it for a directory a jailer built.
func (p *Provider) snapshotsDir() string {
	return filepath.Join(p.cfg.ChrootBase, "billet-snapshots")
}

// errSnapshotNotPublished is a snapshot that is absent, or that is not in the shape
// a jailed VMM may be given. An inspection that could not answer is not this: it is
// returned as itself, because "could not tell" is not "no".
var errSnapshotNotPublished = errors.New("not a published snapshot")

// placeSnapshot links a published snapshot's state and memory into a jail, once its
// compatibility record says this host, this VMM and the guest kernel this restore
// resolved (kernel) are the ones it was taken with.
//
// THE KERNEL'S RULE, FOR THE SAME REASON (see build). A hard link is the same inode,
// so chowning the name inside the jail would hand the one copy every fork maps to
// the account this VMM runs as, and it could rewrite the memory every later fork of
// that golden resumes from. So the links are placed after the chroot is chowned and
// are never chowned themselves, and the source must already be owned by billet and
// read-only: a jailed VMM reads it, nothing it runs as can write it.
//
// THROUGH DESCRIPTORS, NEVER PATHNAMES. Each directory on the way is opened without
// following a symlink and proved to be billet's and writable by no one else, the
// file is judged through its own descriptor, and the link is made relative to the
// directories already held. Only billet's account can rename anything in a directory
// proved that way, so the name linked is the file judged, and the link is checked
// against that file's inode afterwards.
//
// AND NEVER BY COPY. A copy would lose the shared page cache and write gigabytes per
// restore, and a source on another filesystem than the jails is a deployment billet
// refuses rather than one it quietly makes slow.
//
// THE EVIDENCE AGAIN, through the directory the files are linked from: goldenOf
// checked it before anything was claimed, by name, and the name could hold another
// snapshot by now.
func (p *Provider) placeSnapshot(j jail, name, kernel string, spec provider.Spec, want provider.SnapshotEvidence) error {
	if err := checkSnapshotName(name); err != nil {
		return err
	}

	store, err := openOwnedDir(unix.AT_FDCWD, p.snapshotsDir())
	if err != nil {
		return err
	}
	defer unix.Close(store)

	dirFD, err := openOwnedDir(store, name)
	if err != nil {
		return fmt.Errorf("firecracker: the snapshot %s: %w", name, err)
	}

	dir := os.NewFile(uintptr(dirFD), filepath.Join(p.snapshotsDir(), name))
	defer dir.Close()

	// WHERE IT CAN RUN, BEFORE ANYTHING IS LINKED: a snapshot taken on another CPU,
	// host kernel, Firecracker build or guest kernel is refused here, because the
	// VMM would load it and the guest would misbehave after it resumed.
	if err := p.checkCompatibility(dir, kernel, spec, want); err != nil {
		return err
	}

	root, err := unix.Open(j.root(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("firecracker: open the jail root %s: %w", j.root(), err)
	}
	defer unix.Close(root)

	for _, file := range []string{snapshotStateFile, snapshotMemoryFile} {
		if err := linkPublished(dir, root, file, filepath.Join(dir.Name(), file), j.id); err != nil {
			return err
		}
	}

	return nil
}

// linkPublished judges one published file through its descriptor, links it into the
// jail root, and proves the link is that file.
//
// OPENED FOR ITS IDENTITY ALONE (regularfile.OpenIdentityAt: O_PATH on Linux), so a
// device someone published by mistake is refused without being opened: an open is an
// operation on a device, and a watchdog is armed by one.
func linkPublished(dir *os.File, root int, file, path, jailID string) error {
	id, err := regularfile.OpenIdentityAt(dir, file)
	if err != nil {
		return refusalOrUnknown(int(dir.Fd()), file, path, err)
	}
	defer id.Close()

	var src unix.Stat_t
	if err := unix.Fstat(int(id.Fd()), &src); err != nil {
		return fmt.Errorf("firecracker: could not tell whether %s is published: %w", path, err)
	}

	if err := judgePublished(src, path); err != nil {
		return err
	}

	if err := unix.Linkat(int(dir.Fd()), file, root, file, 0); err != nil {
		if errors.Is(err, unix.EXDEV) {
			return fmt.Errorf("firecracker: %s is on another filesystem than the jails, so it cannot "+
				"be linked into one, and billet does not copy a snapshot: %w", path, err)
		}

		return fmt.Errorf("firecracker: link %s into the jail of %s: %w", path, jailID, err)
	}

	// THE SAME FILE, STILL IN THE SAME SHAPE, read through the name the VMM will
	// open, because a check of the source alone says nothing about what the jail
	// now holds.
	var linked unix.Stat_t
	if err := unix.Fstatat(root, file, &linked, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fmt.Errorf("firecracker: could not tell what was linked into the jail of %s: %w", jailID, err)
	}

	if linked.Dev != src.Dev || linked.Ino != src.Ino {
		return fmt.Errorf("firecracker: %w: %s in the jail of %s is not the file published at %s",
			errSnapshotNotPublished, file, jailID, path)
	}

	return judgePublished(linked, path)
}

// openOwnedDir opens a directory without following a symlink and proves it is
// owned by the account billet runs as and writable by no one else.
func openOwnedDir(at int, name string) (int, error) {
	fd, err := unix.Openat(at, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		// A DIRECTORY THAT IS NOT THERE IS A GOLDEN THIS NODE DOES NOT HOLD, which a
		// fetch can bring; a file missing inside one that is there is a publication
		// that is not whole, and stays only a refusal (linkPublished).
		refusal := refusalOrUnknown(at, name, name, err)
		if errors.Is(err, unix.ENOENT) {
			return -1, fmt.Errorf("%w: %w", provider.ErrGoldenAbsent, refusal)
		}

		return -1, refusal
	}

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)

		return -1, fmt.Errorf("firecracker: could not tell who owns %s: %w", name, err)
	}

	if uid := os.Geteuid(); int(st.Uid) != uid {
		unix.Close(fd)

		return -1, fmt.Errorf("firecracker: %w: %s is owned by uid %d, not by the account billet runs as (%d)",
			errSnapshotNotPublished, name, st.Uid, uid)
	}

	if perm := os.FileMode(st.Mode).Perm(); perm&0o022 != 0 {
		unix.Close(fd)

		return -1, fmt.Errorf("firecracker: %w: %s has mode %04o, so someone other than billet could "+
			"replace what it holds", errSnapshotNotPublished, name, perm)
	}

	return fd, nil
}

// refusalOrUnknown says which of the two an open's failure was: absent, or a symlink
// or non-directory where one was required, is a snapshot that is not published;
// anything else is an inspection that could not answer.
//
// A SYMLINK IS NAMED AS ONE ON EVERY PLATFORM. O_NOFOLLOW on a symlink fails with
// ELOOP, but with O_DIRECTORY as well darwin answers ENOTDIR instead, so the name
// itself is looked at, not followed, before the refusal says what it found.
func refusalOrUnknown(at int, name, path string, err error) error {
	switch {
	case errors.Is(err, unix.ENOENT):
		// A FILE MISSING FROM A SNAPSHOT THAT EXISTS IS NOT A GOLDEN ABSENT: the name
		// is taken by one that is not whole, and a fetch could not publish over it.
		// ErrGoldenAbsent is only for the snapshot's own directory (openOwnedDir).
		return fmt.Errorf("firecracker: %w: %s does not exist", errSnapshotNotPublished, path)
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
		var st unix.Stat_t
		if statErr := unix.Fstatat(at, name, &st, unix.AT_SYMLINK_NOFOLLOW); statErr == nil &&
			st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return fmt.Errorf("firecracker: %w: %s is a symlink, and billet judges a snapshot as itself",
				errSnapshotNotPublished, path)
		}

		return fmt.Errorf("firecracker: %w: %s is not what a published snapshot holds there",
			errSnapshotNotPublished, path)
	default:
		return fmt.Errorf("firecracker: could not tell whether %s is published: %w", path, err)
	}
}

// judgePublished proves one stat is of a file a jailed VMM may read and never write.
//
// FROM WHAT IS PROVED, NOT WHAT IS PRESENT: a regular file, owned by the account
// billet runs as, and mode 0444 exactly. Anything else is refused rather than
// repaired, because repairing it would be billet deciding that a file someone else
// could write is the snapshot it published.
func judgePublished(st unix.Stat_t, path string) error {
	mode := os.FileMode(st.Mode & 0o777)

	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
	case unix.S_IFLNK:
		return fmt.Errorf("firecracker: %w: %s is a symlink, and billet judges a snapshot as itself",
			errSnapshotNotPublished, path)
	default:
		return fmt.Errorf("firecracker: %w: %s is not a regular file", errSnapshotNotPublished, path)
	}

	if mode.Perm() != 0o444 {
		return fmt.Errorf("firecracker: %w: %s has mode %04o, and a published snapshot is 0444",
			errSnapshotNotPublished, path, mode.Perm())
	}

	if uid := os.Geteuid(); int(st.Uid) != uid {
		return fmt.Errorf("firecracker: %w: %s is owned by uid %d, not by the account billet runs as (%d)",
			errSnapshotNotPublished, path, st.Uid, uid)
	}

	return nil
}

// checkPublished judges a file by pathname for a caller that holds no directory
// descriptor: the entry is opened for its identity alone, never followed.
func checkPublished(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("firecracker: could not tell whether %s is published: %w", path, err)
	}
	defer dir.Close()

	id, err := regularfile.OpenIdentityAt(dir, filepath.Base(path))
	if err != nil {
		return refusalOrUnknown(int(dir.Fd()), filepath.Base(path), path, err)
	}
	defer id.Close()

	var st unix.Stat_t
	if err := unix.Fstat(int(id.Fd()), &st); err != nil {
		return fmt.Errorf("firecracker: could not tell whether %s is published: %w", path, err)
	}

	return judgePublished(st, path)
}

// samePublished proves a link in a jail is the published file, still read-only.
func samePublished(src, dst string) error {
	if err := checkPublished(dst); err != nil {
		return err
	}

	a, err := os.Lstat(src)
	if err != nil {
		return fmt.Errorf("firecracker: re-read %s: %w", src, err)
	}

	b, err := os.Lstat(dst)
	if err != nil {
		return fmt.Errorf("firecracker: read %s: %w", dst, err)
	}

	if !os.SameFile(a, b) {
		return fmt.Errorf("firecracker: %w: %s is not the file published at %s", errSnapshotNotPublished,
			dst, src)
	}

	return nil
}

// restoreInto loads the snapshot placed in this jail into its freshly started VMM,
// resumes it with this lease's metadata, asks it to make itself unique and records what
// it proved, and only then releases it from the hold its golden was captured at, so its
// agent reads that metadata, as a guest of its own, and nothing of the golden's.
//
// THE VSOCK IS THE JAIL'S OWN, named again (vsock_override) rather than taken from the
// state file: the golden carries the device its capture asked the hold over, and a
// fork's is reached only through its own jail, by this node.
func (p *Provider) restoreInto(
	ctx context.Context, api *vmmAPI, j jail, spec provider.Spec, res resources,
) (*Instance, error) {
	md, err := metadata(spec)
	if err != nil {
		return nil, err
	}

	if err := restore(ctx, api, restoreSpec{
		ID: spec.Name,
		// PATHS INSIDE THE CHROOT, where placeSnapshot linked them.
		Files: snapshotFiles{State: "/" + snapshotStateFile, Memory: "/" + snapshotMemoryFile},
		Tap:   res.Tap,
		Vsock: "/" + guestVsockSocket,
		// Metadata is this lease's, never the golden's: the data store is empty after
		// a load, so nothing of the golden's survives into it.
		Metadata: md,
		// THE CLOCK IS THE BARRIER'S TO SET (#938), never the load's: clock_realtime would
		// advance a kvm-clock golden's clock before the fork is unique, so every timer that
		// came due fired on the golden's identity, before the barrier began. The barrier
		// steps it once the identity, the bus and systemd are the fork's.
		ClockRealtime: false,
		VCPUs:         spec.VCPU,
		MemoryMiB:     int64(spec.Memory) >> 20,
	}); err != nil {
		return nil, err
	}

	// UNIQUE BEFORE IT IS RELEASED (#938): every fork comes back holding the golden's
	// identity and random state, and one never proved unique is never released, so it
	// runs nothing, and the unwind ends it. Recorded before the release, so a fork found
	// released and running is one this node proved.
	id, revision, err := p.proveUnique(ctx, spec.Name)
	if err != nil {
		return nil, err
	}

	// READ AGAIN rather than taken from res, under the lease's lock the start holds, so
	// nothing recorded since the claim is written back over.
	recorded, err := claimedResources(j, res)
	if err != nil {
		return nil, err
	}

	// NOT YET RELEASED, as a record this restore claimed is until it releases: one that
	// says otherwise is not this restore's.
	if recorded.Released || recorded.Unique != nil {
		return nil, fmt.Errorf("firecracker: %s's record says it was proved or released before this restore did", j.id)
	}

	recorded.Unique = &uniqueRecord{MachineID: id.MachineID, HostKeys: id.HostKeys, Hostname: id.Hostname,
		Docker: id.Docker, Barrier: revision}

	if err := p.writeResources(j, recorded); err != nil {
		return nil, err
	}

	// NOT RELEASED TO ASK A PROMPT ITS GUEST WOULD NOT ASK (#1321): a fork whose proof says
	// it predates scheduled runs is refused while still held, so its agent never starts.
	if err := refuseUntakenTask(spec, recorded.Unique); err != nil {
		return nil, fmt.Errorf("firecracker: %s: %w", spec.Name, err)
	}

	// NOT RELEASED FOR A CALLER THAT GAVE UP while it was proved: once a release begins
	// it is carried through on a context of its own (releaseHold), so this is the last
	// point at which the restore's own ending decides.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// ONLY ONCE IT RUNS WITH ITS OWN METADATA: a fork released before that would read
	// an empty document, and one never released runs nothing, which the unwind ends.
	if err := p.releaseHold(ctx, spec.Name); err != nil {
		return nil, err
	}

	return &Instance{ID: spec.Name, Name: spec.Name, Running: true}, nil
}

// checkCompatibility refuses a snapshot whose record does not match this host, or
// is not the golden want names.
func (p *Provider) checkCompatibility(dir *os.File, kernel string, spec provider.Spec, want provider.SnapshotEvidence) error {
	record, digest, err := readCompatibility(dir, filepath.Join(dir.Name(), compatibilityFile))
	if err != nil {
		return err
	}

	if err := record.expected(want, digest, p.owner, dir.Name()); err != nil {
		return err
	}

	guest, err := p.digests.of(kernel)
	if err != nil {
		return fmt.Errorf("firecracker: could not tell where %s can be restored: digest the guest kernel "+
			"%s: %w", dir.Name(), kernel, err)
	}

	host, err := p.hostCompatibility(guest)
	if err != nil {
		return fmt.Errorf("firecracker: could not tell where %s can be restored: %w", dir.Name(), err)
	}

	if diff := record.mismatch(host); diff != "" {
		return fmt.Errorf("firecracker: %w: %s differs in %s", errSnapshotIncompatible, dir.Name(), diff)
	}

	// THE DRIVES THE STATE FILE NAMES, which the fork's jail must hold and its caches
	// attach through: a golden of another count would load against placeholders its
	// VMM has no drives for, and fail only when a cache attaches.
	if record.DriveSlots != provider.MaxVolumes {
		return fmt.Errorf("firecracker: %w: %s declared %d cache drive slots, and a fork here has %d; capture "+
			"the golden again", errSnapshotIncompatible, dir.Name(), record.DriveSlots, provider.MaxVolumes)
	}

	// THE SHAPE THE SNAPSHOT FIXES. The restored guest has the vCPUs and memory it
	// was captured with whatever the spec says, so a spec asking for less would be
	// admitted for less than it uses.
	if record.VCPUs != spec.VCPU || record.Memory != int64(spec.Memory) {
		return fmt.Errorf("firecracker: %w: %s is a guest of %d vCPUs and %d bytes, and the restore "+
			"asks for %d and %d", errSnapshotIncompatible, dir.Name(), record.VCPUs, record.Memory,
			spec.VCPU, int64(spec.Memory))
	}

	return nil
}

// goldenOf reads which system disk a published snapshot was taken with, and the
// generation that disk was cloned from, before anything is claimed for a restore.
//
// THE SNAPSHOT DECIDES THE DISK, NOT THE CALLER: a restored kernel's page cache
// describes the disk its memory was taken with, so the disk is the record's, and a
// caller's image only has to name the same image, which keeps a golden built from
// one image from being restored under a tier of another.
//
// AND THE SNAPSHOT MUST BE THE GOLDEN THE CALLER EXPECTS (want), checked here so a
// snapshot of another deployment or other bytes claims nothing.
func (p *Provider) goldenOf(name string, spec provider.Spec, want provider.SnapshotEvidence) (compatibility, error) {
	if err := checkSnapshotName(name); err != nil {
		return compatibility{}, err
	}

	store, err := openOwnedDir(unix.AT_FDCWD, p.snapshotsDir())
	if err != nil {
		return compatibility{}, err
	}
	defer unix.Close(store)

	dirFD, err := openOwnedDir(store, name)
	if err != nil {
		return compatibility{}, fmt.Errorf("firecracker: the snapshot %s: %w", name, err)
	}

	dir := os.NewFile(uintptr(dirFD), filepath.Join(p.snapshotsDir(), name))
	defer dir.Close()

	record, digest, err := readCompatibility(dir, filepath.Join(dir.Name(), compatibilityFile))
	if err != nil {
		return compatibility{}, err
	}

	recorded, _, recordedOK := strings.Cut(record.Image, "@")
	if !recordedOK || recorded == "" || record.Disk == "" {
		return compatibility{}, fmt.Errorf("firecracker: %w: %s names no system disk or no generation it "+
			"was cloned from", errSnapshotIncompatible, dir.Name())
	}

	if record.DriveSlots != provider.MaxVolumes {
		return compatibility{}, fmt.Errorf("firecracker: %w: %s declared %d cache drive slots, and a fork here "+
			"has %d; capture the golden again", errSnapshotIncompatible, dir.Name(), record.DriveSlots,
			provider.MaxVolumes)
	}

	if asked, _, _ := strings.Cut(spec.Image, "@"); asked != recorded {
		return compatibility{}, fmt.Errorf("firecracker: %w: %s was captured from %s, and the restore "+
			"names %s", errSnapshotIncompatible, dir.Name(), bounded(record.Image), bounded(spec.Image))
	}

	if err := record.expected(want, digest, p.owner, dir.Name()); err != nil {
		return compatibility{}, err
	}

	return record, nil
}

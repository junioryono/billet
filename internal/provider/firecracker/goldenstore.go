package firecracker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/provider"
)

var (
	_ provider.GoldenRemover     = (*Provider)(nil)
	_ provider.GoldenHolder      = (*Provider)(nil)
	_ provider.HostFingerprinter = (*Provider)(nil)
	_ provider.GoldenStore       = (*Provider)(nil)
	_ provider.GoldenSharer      = (*Provider)(nil)
	_ provider.GoldenFetcher     = (*Provider)(nil)
	_ provider.GoldenReclaimer   = (*Provider)(nil)
)

// removingPrefix names a snapshot being removed: renamed out of every restore's reach
// before its files go. checkSnapshotName refuses any name beginning with a dot.
const removingPrefix = ".removing-"

// RemoveGolden removes this node's copy of the golden published as snapshot, which
// must be the one want names, in an order that never lets a restore find half of it.
//
// UNRESTORABLE FIRST: the directory is renamed to a name no restore can name, and the
// store synced, before anything is unlinked. A restore that already linked the files
// into its jail keeps them, because a hard link is the inode, and a VMM running from
// the memory file keeps faulting its pages from that inode until its jail goes, which
// only a proof the VMM is gone permits (ADR-017: the memory file is pinned while
// anything runs from it). Nothing truncates or rewrites a published file, which is
// what would kill such a VMM (measured, #508).
//
// UNDER THE STORE'S PUBLISH LOCK, so no capture or fetch is staging beside it, and a
// removal a crash interrupted is swept with the staging (sweepStaging). A golden this
// node does not hold is already removed; one that is not the golden want names is
// refused and left, so a request can only ever remove what it names.
func (p *Provider) RemoveGolden(ctx context.Context, snapshot string, want provider.SnapshotEvidence) error {
	if err := checkSnapshotName(snapshot); err != nil {
		return err
	}

	held, err := p.openStore(ctx)
	if err != nil {
		return err
	}
	defer held.close()

	// WHAT A KILLED FETCH OR REMOVAL LEFT, on a node that may never capture to sweep it.
	p.sweepStaging(held.path)

	dirFD, err := openOwnedDir(held.fd, snapshot)
	if err != nil {
		if errors.Is(err, provider.ErrGoldenAbsent) {
			return nil
		}

		return fmt.Errorf("firecracker: the snapshot %s: %w", snapshot, err)
	}

	dir := os.NewFile(uintptr(dirFD), filepath.Join(held.path, snapshot))
	record, digest, err := readCompatibility(dir, filepath.Join(dir.Name(), compatibilityFile))
	dir.Close()

	if err != nil {
		return err
	}

	if err := record.expected(want, digest, p.owner, filepath.Join(held.path, snapshot)); err != nil {
		return err
	}

	removing, err := randomName(removingPrefix)
	if err != nil {
		return err
	}

	if err := renameNoReplace(held.fd, snapshot, held.fd, removing); err != nil {
		return fmt.Errorf("firecracker: withdraw the snapshot %s from every restore: %w", snapshot, err)
	}

	if err := p.syncDir(held.path); err != nil {
		return fmt.Errorf("firecracker: the snapshot %s can no longer be restored, and its withdrawal may not "+
			"survive a crash: %w", snapshot, err)
	}

	if err := os.RemoveAll(filepath.Join(held.path, removing)); err != nil {
		return fmt.Errorf("firecracker: the snapshot %s can no longer be restored, and its files are left in "+
			"%s for the next publication, fetch or removal to sweep: %w", snapshot, removing, err)
	}

	return nil
}

// randomName is prefix and 16 random hex characters.
func randomName(prefix string) (string, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", fmt.Errorf("firecracker: name a directory in the snapshot store: %w", err)
	}

	return prefix + hex.EncodeToString(suffix[:]), nil
}

// GoldenHolds reports what still runs from the golden builder captured: the microVMs
// on this node a Restore of it started, read from billet's own record beside each
// jail, and the clones of its system disk in the store, on any node. It decides
// nothing.
func (p *Provider) GoldenHolds(ctx context.Context, builder string) (provider.GoldenHolds, error) {
	if !isLeaseID(builder) {
		return provider.GoldenHolds{}, fmt.Errorf("firecracker: %s does not name a golden's builder",
			bounded(builder))
	}

	dirs, err := p.execDirs()
	if err != nil {
		return provider.GoldenHolds{}, err
	}

	var holds provider.GoldenHolds

	for _, dir := range dirs {
		entries, err := os.ReadDir(filepath.Join(p.cfg.ChrootBase, dir))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}

			return provider.GoldenHolds{}, fmt.Errorf("firecracker: list the microVMs under %s: %w",
				filepath.Join(p.cfg.ChrootBase, dir), err)
		}

		for _, entry := range entries {
			if _, ours := provider.LeaseOf(entry.Name()); !entry.IsDir() || !ours {
				continue
			}

			j := jail{base: p.cfg.ChrootBase, execName: dir, id: entry.Name()}

			if owner, err := ownerOf(j); err != nil || owner != p.owner {
				if err != nil {
					return provider.GoldenHolds{}, fmt.Errorf("firecracker: read which deployment owns %s: %w",
						j.dir(), err)
				}

				continue
			}

			if _, err := os.Lstat(j.shapeFile()); errors.Is(err, os.ErrNotExist) {
				// NO RECORD, NO RESTORE: a restore writes its record before it starts a
				// VMM.
				continue
			}

			shape, err := shapeOf(j)
			if err != nil {
				return provider.GoldenHolds{}, err
			}

			if shape.RestoredFrom != nil && shape.RestoredFrom.Builder == builder {
				holds.Instances = append(holds.Instances, j.id)
			}
		}
	}

	if store, err := p.goldenFiles(); err == nil {
		goldens, err := store.GoldenDisks(ctx)
		if err != nil {
			return provider.GoldenHolds{}, err
		}

		listed := false

		for i := range goldens {
			if goldens[i].Builder != builder {
				continue
			}

			listed = goldens[i].Disk

			// AN ENTRY NOT READ SAYS NOTHING OF WHAT READS IT, never that nothing does.
			if !goldens[i].Read {
				return provider.GoldenHolds{}, fmt.Errorf("firecracker: the store lists the golden of %s but "+
					"could not read it, so what still reads it is unknown", builder)
			}

			holds.Clones = append(holds.Clones, goldens[i].Children...)
		}

		// A RECLAIMED GOLDEN'S DISK IS NO LONGER LISTED, though shared files left behind
		// may be, while forks on any node may still read it from the trash: those are
		// asked of the trash.
		if !listed {
			trashed, err := store.TrashedGoldenClones(ctx, builder)
			if err != nil {
				return provider.GoldenHolds{}, err
			}

			holds.Clones = append(holds.Clones, trashed...)
		}
	}

	return holds, nil
}

// Fingerprint is this host's fingerprint for a guest booting image, an exact
// generation as a golden's record names it: the value a golden's evidence must equal
// to be restored or fetched here.
func (p *Provider) Fingerprint(ctx context.Context, image string) (string, error) {
	kernel, err := p.kernelFor(ctx, image)
	if err != nil {
		return "", err
	}

	guest, err := p.digests.of(kernel)
	if err != nil {
		return "", fmt.Errorf("firecracker: digest the guest kernel %s: %w", kernel, err)
	}

	host, err := p.hostCompatibility(guest)
	if err != nil {
		return "", err
	}

	return host.fingerprint(), nil
}

// StoreID names the store this node keeps goldens' disks and files in.
func (p *Provider) StoreID(ctx context.Context) (string, error) {
	store, err := p.goldenFiles()
	if err != nil {
		return "", err
	}

	return store.StoreID(ctx)
}

// GoldenDisks lists the goldens in this node's store, every deployment's.
func (p *Provider) GoldenDisks(ctx context.Context) ([]provider.GoldenDisk, error) {
	store, err := p.goldenFiles()
	if err != nil {
		return nil, err
	}

	return store.GoldenDisks(ctx)
}

// ReclaimGolden removes from the store the golden builder captured, which this
// deployment published. The caller holds the ledger's proof that nothing names it.
func (p *Provider) ReclaimGolden(ctx context.Context, builder string) error {
	if !isLeaseID(builder) {
		return fmt.Errorf("firecracker: %s does not name a golden's builder", bounded(builder))
	}

	// NOT WHILE THIS NODE STILL HOLDS ITS BUILDER: a jail is a builder not yet
	// destroyed, whose device may still map the golden's disk though the store sees no
	// watch on it for a moment (a lapsed watch the kernel registers again).
	// UNDER EVERY FIRECRACKER BUILD'S DIRECTORY, since a builder launched before an
	// upgrade of the VMM lives under the old one's.
	switch _, held, err := p.findJail(provider.InstanceName(builder)); {
	case err != nil:
		return fmt.Errorf("firecracker: could not tell whether this node still holds the builder of %s: %w",
			builder, err)
	case held:
		return fmt.Errorf("firecracker: %w: this node still holds the builder %s, so its golden is not "+
			"reclaimed until it is destroyed", provider.ErrGoldenInUse, provider.InstanceName(builder))
	}

	store, err := p.goldenFiles()
	if err != nil {
		return err
	}

	return store.ReclaimGolden(ctx, builder, p.owner)
}

// ShareGolden copies the golden published here as snapshot, which must be the one
// want names, into the store beside its disk, so another node of the store can fetch
// it.
//
// CHECKED AND OPENED UNDER THE PUBLISH LOCK, COPIED WITHOUT IT. The copy takes as long
// as the guest's memory does, and a capture or a fetch waiting that long for the lock
// would hold everything waiting behind it. What is copied is read through the
// descriptors opened while the golden was proved the one want names, so a removal or a
// new publication under the name since changes nothing that is shared.
func (p *Provider) ShareGolden(ctx context.Context, snapshot string, want provider.SnapshotEvidence) error {
	if err := checkSnapshotName(snapshot); err != nil {
		return err
	}

	store, err := p.goldenFiles()
	if err != nil {
		return err
	}

	state, memory, raw, err := p.openedForShare(ctx, snapshot, want)
	if err != nil {
		return err
	}
	defer state.f.Close()
	defer memory.f.Close()

	return store.ShareGoldenFiles(ctx, want.Builder, p.owner, state.f, state.size, memory.f, memory.size, raw)
}

// sharedFile is a published file opened for a share, and its size.
type sharedFile struct {
	f    *os.File
	size int64
}

// openedForShare proves, under the publish lock, that snapshot is the golden want names,
// and opens its state and memory, each judged through its own descriptor as published
// (regular, 0444, billet's), answering them with the record's bytes.
func (p *Provider) openedForShare(
	ctx context.Context, snapshot string, want provider.SnapshotEvidence,
) (sharedFile, sharedFile, []byte, error) {
	held, err := p.openStore(ctx)
	if err != nil {
		return sharedFile{}, sharedFile{}, nil, err
	}
	defer held.close()

	dirFD, err := openOwnedDir(held.fd, snapshot)
	if err != nil {
		return sharedFile{}, sharedFile{}, nil, fmt.Errorf("firecracker: the snapshot %s: %w", snapshot, err)
	}

	dir := os.NewFile(uintptr(dirFD), filepath.Join(held.path, snapshot))
	defer dir.Close()

	record, raw, err := readCompatibilityBytes(dir, filepath.Join(dir.Name(), compatibilityFile))
	if err != nil {
		return sharedFile{}, sharedFile{}, nil, err
	}

	if err := record.expected(want, recordDigest(raw), p.owner, dir.Name()); err != nil {
		return sharedFile{}, sharedFile{}, nil, err
	}

	opened := make([]sharedFile, 0, 2)

	for _, file := range []string{snapshotStateFile, snapshotMemoryFile} {
		f, err := openPublished(dir, file)
		if err != nil {
			for _, o := range opened {
				o.f.Close()
			}

			return sharedFile{}, sharedFile{}, nil, err
		}

		opened = append(opened, f)
	}

	return opened[0], opened[1], raw, nil
}

// openPublished opens one published file of a snapshot directory for reading, without
// following a link or waiting on one that is not regular, and judges it through that
// descriptor.
func openPublished(dir *os.File, file string) (sharedFile, error) {
	path := filepath.Join(dir.Name(), file)

	fd, err := unix.Openat(int(dir.Fd()), file, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return sharedFile{}, refusalOrUnknown(int(dir.Fd()), file, path, err)
	}

	f := os.NewFile(uintptr(fd), path)

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		f.Close()

		return sharedFile{}, fmt.Errorf("firecracker: could not tell whether %s is published: %w", path, err)
	}

	if err := judgePublished(st, path); err != nil {
		f.Close()

		return sharedFile{}, err
	}

	return sharedFile{f: f, size: st.Size}, nil
}

// FetchGolden publishes here, as snapshot, the golden another node of this store
// shared, which must be the one want names.
//
// EVERYTHING IS BOUNDED BEFORE ANYTHING IS COPIED. The share's record is read from the
// store first, and must be the record want names (by its digest), this deployment's,
// and of a guest this host can restore (its fingerprint, recomputed here); the files'
// sizes must be within the bounds a capture copies within: a state's, and the
// record's memory. Only then are they copied, each held to its size as it arrives
// (the store refuses a byte past it), so a store holding another golden's bytes under
// these names fills nothing but the size the record allows.
//
// AND DIGESTED ON ARRIVAL (ADR-017): a golden that moves between nodes crosses a trust
// boundary, so the state and memory are digested as they arrive and must be want's.
// The copy is published like a capture: sealed 0444 in a staging directory and renamed
// into place in one step that refuses an existing name.
//
// STAGED WITHOUT THE PUBLISH LOCK, which is taken only to publish: the copy takes as
// long as the guest's memory does, and everything else that publishes would wait on
// it. The staging directory is flocked while it fills, so a sweep under the lock
// passes over it (sweepStaging), and one a killed fetch left is swept as before.
//
// IDEMPOTENT: the golden already published here as snapshot is success; another
// golden published under that name is refused.
func (p *Provider) FetchGolden(ctx context.Context, snapshot string, want provider.SnapshotEvidence) error {
	if err := checkSnapshotName(snapshot); err != nil {
		return err
	}

	if missing := want.Missing(); missing != "" {
		return fmt.Errorf("firecracker: %w: the fetch of %s was given no %s to check it against",
			errSnapshotNotExpected, snapshot, missing)
	}

	if want.Deployment != p.owner || !isLeaseID(want.Builder) {
		return fmt.Errorf("firecracker: %w: %s names deployment %s and builder %s, and this node fetches "+
			"only its own deployment's goldens", errSnapshotNotExpected, snapshot, bounded(want.Deployment),
			bounded(want.Builder))
	}

	store, err := p.goldenFiles()
	if err != nil {
		return err
	}

	if done, err := p.publishedAs(snapshot, want); done || err != nil {
		return err
	}

	raw, deployment, stateSize, memorySize, err := store.SharedGolden(ctx, want.Builder)
	if err != nil {
		return fmt.Errorf("firecracker: the golden %s is not shared in this node's store: %w", want.Builder, err)
	}

	path := "the shared golden " + want.Builder

	record, err := parseCompatibility(raw, path)
	if err != nil {
		return err
	}

	if deployment != p.owner {
		return fmt.Errorf("firecracker: %w: %s was shared by deployment %s", errSnapshotNotExpected, path,
			bounded(deployment))
	}

	if err := record.expected(want, recordDigest(raw), p.owner, path); err != nil {
		return err
	}

	if err := p.checkFetchedHost(ctx, record, path); err != nil {
		return err
	}

	// THE BOUNDS A CAPTURE COPIES WITHIN (copyOut): a state no larger than any state,
	// and a memory no larger than the guest the record describes.
	if stateSize <= 0 || stateSize > maxCapturedState || memorySize <= 0 || memorySize > record.Memory {
		return fmt.Errorf("firecracker: %w: %s holds a state of %d bytes and a memory of %d, and its record "+
			"is a guest of %d", errSnapshotNotExpected, path, stateSize, memorySize, record.Memory)
	}

	return p.publishFetched(ctx, store, snapshot, want, raw, stateSize, memorySize)
}

// publishedAs reports whether the golden want names is already published as snapshot,
// refusing another golden published under that name.
func (p *Provider) publishedAs(snapshot string, want provider.SnapshotEvidence) (bool, error) {
	store, err := openOwnedDir(unix.AT_FDCWD, p.snapshotsDir())
	if err != nil {
		if errors.Is(err, provider.ErrGoldenAbsent) {
			return false, nil
		}

		return false, err
	}
	defer unix.Close(store)

	dirFD, err := openOwnedDir(store, snapshot)
	if err != nil {
		if errors.Is(err, provider.ErrGoldenAbsent) {
			return false, nil
		}

		return false, fmt.Errorf("firecracker: the snapshot %s: %w", snapshot, err)
	}

	dir := os.NewFile(uintptr(dirFD), filepath.Join(p.snapshotsDir(), snapshot))
	defer dir.Close()

	record, digest, err := readCompatibility(dir, filepath.Join(dir.Name(), compatibilityFile))
	if err != nil {
		return false, err
	}

	if err := record.expected(want, digest, p.owner, dir.Name()); err != nil {
		return false, fmt.Errorf("firecracker: another golden is published as %s here: %w", snapshot, err)
	}

	return true, nil
}

// checkFetchedHost refuses a golden this host could not restore: its record's host
// fields against this host's for the guest kernel its image resolves to here.
func (p *Provider) checkFetchedHost(ctx context.Context, record compatibility, path string) error {
	kernel, err := p.kernelFor(ctx, record.Image)
	if err != nil {
		return fmt.Errorf("firecracker: could not tell whether %s can be restored here: %w", path, err)
	}

	guest, err := p.digests.of(kernel)
	if err != nil {
		return fmt.Errorf("firecracker: could not tell whether %s can be restored here: digest the guest "+
			"kernel %s: %w", path, kernel, err)
	}

	host, err := p.hostCompatibility(guest)
	if err != nil {
		return fmt.Errorf("firecracker: could not tell whether %s can be restored here: %w", path, err)
	}

	if diff := record.mismatch(host); diff != "" {
		return fmt.Errorf("firecracker: %w: %s differs in %s", errSnapshotIncompatible, path, diff)
	}

	// BEFORE ANYTHING IS COPIED: a golden of another count of drive slots is refused by
	// every restore here, so fetching it would only fill the disk.
	if record.DriveSlots != provider.MaxVolumes {
		return fmt.Errorf("firecracker: %w: %s declared %d cache drive slots, and a fork here has %d",
			errSnapshotIncompatible, path, record.DriveSlots, provider.MaxVolumes)
	}

	return nil
}

// publishFetched copies a share into a staging directory it holds, digesting what
// arrives, seals it, and renames it into place as snapshot under the publish lock.
func (p *Provider) publishFetched(
	ctx context.Context, store GoldenFileStore, snapshot string, want provider.SnapshotEvidence, raw []byte,
	stateSize, memorySize int64,
) error {
	storePath := p.snapshotsDir()

	if err := os.MkdirAll(storePath, 0o755); err != nil {
		return fmt.Errorf("firecracker: create the snapshot store %s: %w", storePath, err)
	}

	storeFD, err := openOwnedDir(unix.AT_FDCWD, storePath)
	if err != nil {
		return err
	}
	defer unix.Close(storeFD)

	staging, stagingFD, err := p.newFetchStaging(ctx, storeFD, snapshot)
	if err != nil {
		return err
	}
	defer unix.Close(stagingFD)

	stagingPath := filepath.Join(storePath, staging)

	fail := func(err error) error {
		if rmErr := os.RemoveAll(stagingPath); rmErr != nil {
			return errors.Join(err, fmt.Errorf("firecracker: remove the staged snapshot %s: %w", stagingPath, rmErr))
		}

		return err
	}

	if err := p.fetchInto(ctx, store, stagingFD, want, stateSize, memorySize); err != nil {
		return fail(err)
	}

	if err := p.writePublished(stagingFD, compatibilityFile, raw); err != nil {
		return fail(err)
	}

	if err := unix.Fchmod(stagingFD, 0o755); err != nil {
		return fail(fmt.Errorf("firecracker: open the staged snapshot %s for reading: %w", staging, err))
	}

	if err := unix.Fsync(stagingFD); err != nil {
		return fail(fmt.Errorf("firecracker: sync the staged snapshot %s: %w", staging, err))
	}

	held, err := p.openStore(ctx)
	if err != nil {
		return fail(err)
	}
	defer held.close()

	// WHAT A KILLED FETCH OR REMOVAL LEFT, on a node that may never capture to sweep
	// it; this fetch's own staging is held, and passed over.
	p.sweepStaging(held.path)

	// ASKED AGAIN UNDER THE LOCK: a fetch of the same golden that took it first has
	// published it by now, and this one is then already done.
	if done, err := p.publishedAs(snapshot, want); done || err != nil {
		return fail(err)
	}

	if err := renameNoReplace(held.fd, staging, held.fd, snapshot); err != nil {
		return fail(fmt.Errorf("firecracker: publish the fetched snapshot %s, which billet never replaces: %w",
			snapshot, err))
	}

	if err := p.syncDir(held.path); err != nil {
		return fmt.Errorf("firecracker: %w: sync the fetched snapshot %s: %w", errPublishedNotDurable, snapshot, err)
	}

	if err := p.syncDir(filepath.Dir(held.path)); err != nil {
		return fmt.Errorf("firecracker: %w: sync the snapshot store %s: %w", errPublishedNotDurable, held.path, err)
	}

	return nil
}

// newFetchStaging makes a staging directory for a fetch and takes its lock, both under
// the store's publish lock, which it then lets go: a sweep (which runs only under that
// lock) can never find the directory before it is held, and the fetch holds it, not the
// publish lock, while it fills.
func (p *Provider) newFetchStaging(ctx context.Context, storeFD int, snapshot string) (string, int, error) {
	held, err := p.openStore(ctx)
	if err != nil {
		return "", -1, err
	}
	defer held.close()

	// BEFORE THIS FETCH TAKES ANY ROOM: what a killed fetch left can be as large as a
	// guest's memory, and a node that only fetches would otherwise fill up with them.
	p.sweepStaging(held.path)

	staging, err := randomName(stagingPrefix)
	if err != nil {
		return "", -1, err
	}

	if err := unix.Mkdirat(storeFD, staging, 0o700); err != nil {
		return "", -1, fmt.Errorf("firecracker: stage the fetched snapshot %s: %w", snapshot, err)
	}

	fd, err := unix.Openat(storeFD, staging, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", -1, errors.Join(fmt.Errorf("firecracker: open the staged snapshot %s: %w", staging, err),
			os.RemoveAll(filepath.Join(held.path, staging)))
	}

	// HELD UNTIL IT IS PUBLISHED OR REMOVED; the descriptor's close lets it go.
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return "", -1, errors.Join(fmt.Errorf("firecracker: hold the staged snapshot %s: %w", staging, err),
			unix.Close(fd), os.RemoveAll(filepath.Join(held.path, staging)))
	}

	return staging, fd, nil
}

// fetchInto copies a share's state and memory into new files in a staging directory,
// each held to its size by the store and digested as it arrives, refuses either whose
// digest is not want's, and seals both read-only and durable.
func (p *Provider) fetchInto(
	ctx context.Context, store GoldenFileStore, stagingFD int, want provider.SnapshotEvidence,
	stateSize, memorySize int64,
) error {
	type fetched struct {
		name, want string
		file       *os.File
		hash       hash.Hash
	}

	files := []*fetched{
		{name: snapshotStateFile, want: want.State, hash: sha256.New()},
		{name: snapshotMemoryFile, want: want.Memory, hash: sha256.New()},
	}

	defer func() {
		for _, f := range files {
			if f.file != nil {
				f.file.Close()
			}
		}
	}()

	for _, f := range files {
		fd, err := unix.Openat(stagingFD, f.name,
			unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o400)
		if err != nil {
			return fmt.Errorf("firecracker: stage the fetched %s: %w", f.name, err)
		}

		f.file = os.NewFile(uintptr(fd), f.name)
	}

	if err := store.FetchGoldenFiles(ctx, want.Builder, io.MultiWriter(files[0].file, files[0].hash),
		io.MultiWriter(files[1].file, files[1].hash), stateSize, memorySize); err != nil {
		// NOT A REFUSAL OF THE GOLDEN: a store that timed out, a disk that filled or a
		// share removed mid-copy says nothing about whether it is the golden named.
		return fmt.Errorf("firecracker: fetch the golden %s: %w", want.Builder, err)
	}

	for _, f := range files {
		if got := "sha256:" + hex.EncodeToString(f.hash.Sum(nil)); got != f.want {
			return fmt.Errorf("firecracker: %w: the fetched %s has digest %s, and the golden's is %s",
				errSnapshotNotExpected, f.name, got, bounded(f.want))
		}

		if err := p.sealPublished(f.file, f.name); err != nil {
			return err
		}
	}

	return nil
}

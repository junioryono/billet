package firecracker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
			"%s for the next publication to sweep: %w", snapshot, removing, err)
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
				// NO RECORD, NO RESTORE: a restore writes its record before it starts a VMM.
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

		for i := range goldens {
			if goldens[i].Builder == builder {
				holds.Clones = append(holds.Clones, goldens[i].Children...)
			}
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

	store, err := p.goldenFiles()
	if err != nil {
		return err
	}

	return store.ReclaimGolden(ctx, builder, p.owner)
}

// ShareGolden copies the golden published here as snapshot, which must be the one
// want names, into the store beside its disk, so another node of the store can fetch
// it. Under the publish lock, so a removal never takes the files from under the copy.
func (p *Provider) ShareGolden(ctx context.Context, snapshot string, want provider.SnapshotEvidence) error {
	if err := checkSnapshotName(snapshot); err != nil {
		return err
	}

	store, err := p.goldenFiles()
	if err != nil {
		return err
	}

	held, err := p.openStore(ctx)
	if err != nil {
		return err
	}
	defer held.close()

	dirFD, err := openOwnedDir(held.fd, snapshot)
	if err != nil {
		return fmt.Errorf("firecracker: the snapshot %s: %w", snapshot, err)
	}

	dir := os.NewFile(uintptr(dirFD), filepath.Join(held.path, snapshot))
	defer dir.Close()

	record, raw, err := readCompatibilityBytes(dir, filepath.Join(dir.Name(), compatibilityFile))
	if err != nil {
		return err
	}

	if err := record.expected(want, recordDigest(raw), p.owner, dir.Name()); err != nil {
		return err
	}

	// THE PATHS ARE IN BILLET'S STORE, under a lock no removal passes, in a directory
	// nobody else can write (openOwnedDir), and each was judged read-only at its
	// publication; rbd reads them by path.
	for _, file := range []string{snapshotStateFile, snapshotMemoryFile} {
		if err := checkPublished(filepath.Join(dir.Name(), file)); err != nil {
			return err
		}
	}

	return store.ShareGoldenFiles(ctx, want.Builder, p.owner, filepath.Join(dir.Name(), snapshotStateFile),
		filepath.Join(dir.Name(), snapshotMemoryFile), raw)
}

// FetchGolden publishes here, as snapshot, the golden another node of this store
// shared, which must be the one want names.
//
// EVERYTHING IS BOUNDED BEFORE ANYTHING IS COPIED. The share's record is read from the
// store first, and must be the record want names (by its digest), this deployment's,
// and of a guest this host can restore (its fingerprint, recomputed here); the files'
// sizes must be within the bounds a capture copies within: a state's, and the
// record's memory. Only then are they
// copied, and a store holding another golden's bytes under these names fills nothing
// but the size the record allows.
//
// AND DIGESTED ON ARRIVAL (ADR-017): a golden that moves between nodes crosses a trust
// boundary, so the state and memory are digested as they arrived and must be want's.
// The copy is published like a capture: staged under the publish lock, sealed 0444,
// and renamed into place in one step that refuses an existing name.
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

	held, err := p.openStore(ctx)
	if err != nil {
		return err
	}
	defer held.close()

	return p.publishFetched(ctx, held, snapshot, want, raw, stateSize, memorySize)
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

	return nil
}

// publishFetched copies a share into a staging directory, digests what arrived, seals
// it and renames it into place as snapshot.
func (p *Provider) publishFetched(
	ctx context.Context, held heldStore, snapshot string, want provider.SnapshotEvidence, raw []byte,
	stateSize, memorySize int64,
) error {
	store, err := p.goldenFiles()
	if err != nil {
		return err
	}

	p.sweepStaging(held.path)

	staging, err := randomName(stagingPrefix)
	if err != nil {
		return err
	}

	stagingPath := filepath.Join(held.path, staging)

	if err := unix.Mkdirat(held.fd, staging, 0o700); err != nil {
		return fmt.Errorf("firecracker: stage the fetched snapshot %s: %w", snapshot, err)
	}

	fail := func(err error) error {
		if rmErr := os.RemoveAll(stagingPath); rmErr != nil {
			return errors.Join(err, fmt.Errorf("firecracker: remove the staged snapshot %s: %w", stagingPath, rmErr))
		}

		return err
	}

	if err := store.FetchGoldenFiles(ctx, want.Builder, filepath.Join(stagingPath, snapshotStateFile),
		filepath.Join(stagingPath, snapshotMemoryFile)); err != nil {
		return fail(fmt.Errorf("firecracker: fetch the golden %s: %w", want.Builder, err))
	}

	stagingFD, err := unix.Openat(held.fd, staging, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fail(fmt.Errorf("firecracker: open the staged snapshot %s: %w", staging, err))
	}
	defer unix.Close(stagingFD)

	for _, f := range []struct {
		name, want string
		size       int64
	}{
		{snapshotStateFile, want.State, stateSize},
		{snapshotMemoryFile, want.Memory, memorySize},
	} {
		if err := p.sealFetched(ctx, stagingFD, f.name, f.want, f.size); err != nil {
			return fail(err)
		}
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

// sealFetched proves one fetched file is a regular file of exactly size bytes whose
// SHA-256 is want, then makes it read-only and durable as a published file is.
func (p *Provider) sealFetched(ctx context.Context, stagingFD int, name, want string, size int64) error {
	fd, err := unix.Openat(stagingFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("firecracker: open the fetched %s: %w", name, err)
	}

	f := os.NewFile(uintptr(fd), name)
	defer f.Close()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("firecracker: read the fetched %s: %w", name, err)
	}

	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size != size {
		return fmt.Errorf("firecracker: %w: the fetched %s is not a file of the %d bytes its share records",
			errSnapshotNotExpected, name, size)
	}

	hash := sha256.New()

	for copied := int64(0); copied < size; {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("firecracker: digesting the fetched %s was canceled: %w", name, err)
		}

		n, err := io.CopyN(hash, f, min(copyChunk, size-copied))
		copied += n

		if err != nil {
			return fmt.Errorf("firecracker: digest the fetched %s: %w", name, err)
		}
	}

	if got := "sha256:" + hex.EncodeToString(hash.Sum(nil)); got != want {
		return fmt.Errorf("firecracker: %w: the fetched %s has digest %s, and the golden's is %s",
			errSnapshotNotExpected, name, got, bounded(want))
	}

	return p.sealPublished(f, name)
}

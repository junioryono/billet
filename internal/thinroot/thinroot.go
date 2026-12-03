// Package thinroot is a Firecracker node's root disks as thin volumes on a pool it
// owns, over an origin clone of each generation in the site's Ceph store
// (ADR-033). A Disk is a firecracker.RootDisk by its methods, as the Ceph store
// is, so the provider imports neither; internal/app chooses which a node uses.
package thinroot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/thinpool"
)

// Store is what a Disk asks of the site's Ceph store: the generation questions every
// root disk answers, the origin calls, and the discard and purge of the RBD clones a
// node made before its root disks moved to a pool.
type Store interface {
	ResolveGeneration(ctx context.Context, image, guestContract string) (string, error)
	KernelFor(ctx context.Context, image, generation string) (string, bool, error)
	GenerationGone(err error) bool
	CreateOrigin(ctx context.Context, prefix, generation string) (string, error)
	MapOrigin(ctx context.Context, generation, name string) (*ceph.OriginDevice, error)
	ReleaseOrigin(ctx context.Context, name string) error
	Origins(ctx context.Context, prefix string) ([]string, error)
	DiscardRoot(ctx context.Context, name string) error
	PurgeTrash(ctx context.Context) (int, error)
	RemoveRootGeneration(ctx context.Context, name, generation string) error
	StoreID(ctx context.Context) (string, error)
}

// RootStore is what a jail records of a root disk made as a thin volume: this node's pool,
// which no store's configuration moves (#1285).
const RootStore = "thin"

// lockFile is the lock beside the registry that every process serialises on.
const lockFile = "thin-volumes.lock"

// lockWait bounds the wait for another process's hold of the lock. A launch's
// longest hold is an origin's clone and map, each under its rbd bound.
var lockWait = 5 * time.Minute

// Disk is a node's root disks as thin volumes. Its zero value is not usable; New
// makes one.
type Disk struct {
	log    *slog.Logger
	store  Store
	pool   *thinpool.Pool
	dir    string
	prefix string
	// fillLimit is the fraction of the pool's data or metadata past which a launch is
	// refused.
	fillLimit float64

	// mu serialises this process's calls; the lock file serialises processes, of
	// which a node can have two during a handover.
	mu sync.Mutex
}

// New makes a Disk of pool's volumes over store's origins, recording them under
// dir (node.state_dir), its origins named under prefix (ceph.OriginPrefixFor of the
// deployment and node), refusing launches past fillLimitPercent of the pool.
func New(log *slog.Logger, store Store, pool *thinpool.Pool, dir, prefix string, fillLimitPercent int) (*Disk, error) {
	switch {
	case log == nil || store == nil || pool == nil:
		return nil, errors.New("thinroot: a disk needs a logger, a store and a pool")
	case !filepath.IsAbs(dir):
		return nil, fmt.Errorf("thinroot: the state directory %q is not absolute", dir)
	case prefix == "":
		return nil, errors.New("thinroot: a disk needs the prefix its origins are named under")
	case fillLimitPercent < 1 || fillLimitPercent > 99:
		return nil, fmt.Errorf("thinroot: a fill limit of %d%% leaves no room or no pool", fillLimitPercent)
	}

	return &Disk{log: log, store: store, pool: pool, dir: dir, prefix: prefix,
		fillLimit: float64(fillLimitPercent) / 100}, nil
}

// ErrPoolFull is a launch refused because the pool is past its fill limit, out of
// space, read-only or asking for a check: the guests already running need its room.
var ErrPoolFull = errors.New("thinroot: the root pool is too full for another root disk")

// roomForAnother refuses a launch the pool has no room for, or whose room cannot be
// told.
func (d *Disk) roomForAnother(ctx context.Context) error {
	status, err := d.pool.Observe(ctx)
	if err != nil {
		return fmt.Errorf("thinroot: how full the root pool is cannot be told, so nothing is launched on it: %w", err)
	}

	// A FAILED POOL REPORTS NO COUNTERS: its fill is unknown, not full.
	if status.Failed {
		return fmt.Errorf("%w: the kernel has failed it, and its fill is unknown", ErrPoolFull)
	}

	if status.OutOfSpace || status.ReadOnly || status.NeedsCheck || status.DataFill() >= d.fillLimit ||
		status.MetadataFill() >= d.fillLimit {
		return fmt.Errorf("%w: data %.0f%%, metadata %.0f%% full against a limit of %.0f%%, out of space %v, "+
			"read-only %v, needs a check %v", ErrPoolFull, 100*status.DataFill(), 100*status.MetadataFill(),
			100*d.fillLimit, status.OutOfSpace, status.ReadOnly, status.NeedsCheck)
	}

	return nil
}

// LostWrites answers the root disks whose guests may have lost writes to a full
// pool, which the provider stops (ADR-033). While the pool is out of space, its
// metadata read-only or failed, every recorded volume is marked so, durably; a mark
// stays until its volume is discarded, so a pool that frees room as the first guests
// stop, or a node that restarts, still stops the rest.
//
// THE MARK, NOT THE POOL'S PRESENT STATE, IS THE OBLIGATION: a guest's writes that
// failed while the pool was full are lost whether or not it has room now.
func (d *Disk) LostWrites(ctx context.Context) ([]string, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return nil, err
	}

	// A STATUS THAT CANNOT BE READ MARKS NOTHING NEW, and hides nothing already
	// marked: a mark is an obligation whatever the pool says now.
	status, err := d.pool.Observe(ctx)
	if err != nil {
		lost := markedVolumes(reg)
		if len(lost) == 0 {
			return nil, fmt.Errorf("thinroot: whether the root pool ran out of space cannot be told: %w", err)
		}

		d.log.Warn("the root pool's status cannot be read; stopping the guests it already marked", "error", err)

		return durableMarks(reg, lost)
	}

	if status.OutOfSpace || status.ReadOnly || status.Failed {
		marked, err := reg.MarkLostWrites()
		if err != nil {
			return nil, err
		}

		if marked > 0 {
			d.log.Error("the root pool ran out of space or failed, so every guest on it may have lost writes and "+
				"will be stopped", "marked", marked, "out_of_space", status.OutOfSpace, "read_only", status.ReadOnly,
				"failed", status.Failed)
		}
	}

	return durableMarks(reg, markedVolumes(reg))
}

// durableMarks answers marks once the registry's directory is flushed: marks a crash
// left between the registry's rename and that flush are obligations a power loss
// could otherwise take.
func durableMarks(reg *thinpool.Registry, lost []string) ([]string, error) {
	if len(lost) == 0 {
		return nil, nil
	}

	if err := reg.Sync(); err != nil {
		return nil, err
	}

	return lost, nil
}

// markedVolumes is the volumes the registry marks as having lost writes, by name.
func markedVolumes(reg *thinpool.Registry) []string {
	var lost []string

	for _, v := range reg.Volumes() {
		if v.LostWrites {
			lost = append(lost, v.Name)
		}
	}

	return lost
}

// roomFor refuses a volume of sectors larger than the pool's free data: written in
// full, it would fill the pool alone.
func (d *Disk) roomFor(ctx context.Context, sectors int64) error {
	status, err := d.pool.Observe(ctx)
	if err != nil {
		return fmt.Errorf("thinroot: how full the root pool is cannot be told, so nothing is launched on it: %w", err)
	}

	free := (status.DataTotal - status.DataUsed) * thinpool.BlockBytes
	if sectors*512 > free {
		return fmt.Errorf("%w: a root disk of %d bytes is larger than the pool's %d free bytes, so it alone could "+
			"fill the pool", ErrPoolFull, sectors*512, free)
	}

	return nil
}

// ResolveGeneration asks the store.
func (d *Disk) ResolveGeneration(ctx context.Context, image, guestContract string) (string, error) {
	return d.store.ResolveGeneration(ctx, image, guestContract)
}

// KernelFor asks the store.
func (d *Disk) KernelFor(ctx context.Context, image, generation string) (string, bool, error) {
	return d.store.KernelFor(ctx, image, generation)
}

// GenerationGone asks the store, whose errors CloneRoot wraps.
func (d *Disk) GenerationGone(err error) bool { return d.store.GenerationGone(err) }

// RemoveRootGeneration removes a capture's generation from a builder's root disk clone
// in the store (#1267). A thin volume is never captured, but a clone made before the node
// moved to a root pool may have been, and its teardown removes what its capture recorded
// before the clone is discarded, as DiscardRoot discards such a clone.
func (d *Disk) RemoveRootGeneration(ctx context.Context, name, generation string) error {
	return d.store.RemoveRootGeneration(ctx, name, generation)
}

// PurgeTrash purges the store's trash, where released origins and the RBD clones of
// a node's earlier root disks go.
func (d *Disk) PurgeTrash(ctx context.Context) (int, error) { return d.store.PurgeTrash(ctx) }

// CloneRoot makes the thin volume name over generation's origin, of capacity or the
// origin's size if larger, and answers its device.
//
// RECORDED BEFORE IT IS MADE (the registry's Reserve), so a node that restarts finds
// it; an origin is recorded only after it is made, and one a crash left unrecorded
// is released by Reclaim. The origin's device is held open until the volume holds
// it, so its number cannot go to another image in between.
func (d *Disk) CloneRoot(ctx context.Context, generation, name string, capacity config.ByteSize) (string, error) {
	if capacity < 0 {
		return "", fmt.Errorf("thinroot: root disk %s cannot have a negative capacity, got %s", name, capacity)
	}

	unlock, err := d.lock(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()

	if err := d.roomForAnother(ctx); err != nil {
		return "", err
	}

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return "", err
	}

	// A RECORD OF THIS NAME IS A LAUNCH A CRASH CUT SHORT, which no guest uses: the
	// provider claims a lease's jail before it asks for the disk and refuses a jail
	// that exists. Its volume, if any, is removed and made again.
	if stale, ok := reg.Lookup(name); ok {
		if err := d.removeVolume(ctx, reg, stale); err != nil {
			return "", err
		}
	}

	origin, err := d.originFor(ctx, reg, generation)
	if err != nil {
		return "", err
	}

	held, err := d.store.MapOrigin(ctx, generation, origin)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := held.Close(); err != nil {
			d.log.Warn("could not let an origin's device go", "origin", origin, "error", err)
		}
	}()

	size := max(int64(capacity), held.Size)
	sectors := (size-1)/512 + 1

	// ASKED AGAIN AFTER THE ORIGIN, which can take an rbd clone and a map: the
	// guests already running go on writing meanwhile. And the volume must fit in the
	// room left, so no job's own disk can fill the pool alone (ADR-029's amendment).
	if err := d.roomForAnother(ctx); err != nil {
		return "", err
	}

	if err := d.roomFor(ctx, sectors); err != nil {
		return "", err
	}

	volume, err := reg.Reserve(name, origin)
	if err != nil {
		return "", err
	}

	err = d.pool.CreateVolume(ctx, volume.ID, name, held.Path, sectors)

	// AND ONCE MORE AFTER THE VOLUME: a pool that filled while it was made gives no
	// root disk, since the guest's first writes would fail.
	if err == nil {
		err = d.roomForAnother(ctx)
	}

	if err != nil {
		// THE RECORD GOES ONLY WITH THE VOLUME: a failure can leave the thin id in
		// the pool (CreateVolume joins its deletion's failure), and a record that
		// went first would leave it to nobody. The removal is idempotent; one that
		// fails keeps the record for the jail's teardown.
		cleanupCtx := context.WithoutCancel(ctx)
		if removeErr := d.removeVolume(cleanupCtx, reg, volume); removeErr != nil {
			return "", errors.Join(err, removeErr)
		}

		return "", err
	}

	return "/dev/mapper/" + name, nil
}

// originFor is the recorded origin of generation, made and recorded if there is none.
func (d *Disk) originFor(ctx context.Context, reg *thinpool.Registry, generation string) (string, error) {
	if origin, ok := reg.OriginFor(generation); ok {
		return origin, nil
	}

	origin, err := d.store.CreateOrigin(ctx, d.prefix, generation)
	if err != nil {
		return "", err
	}

	if err := reg.RecordOrigin(origin, generation); err != nil {
		// AN ORIGIN NOTHING RECORDS is released now if it can be, and by Reclaim if
		// not, which lists the prefix.
		if releaseErr := d.store.ReleaseOrigin(context.WithoutCancel(ctx), origin); releaseErr != nil {
			return "", errors.Join(err, releaseErr)
		}

		return "", err
	}

	return origin, nil
}

// RootStoreID names where this disk makes a root disk: a thin volume in this node's pool.
func (d *Disk) RootStoreID(context.Context) (string, error) {
	return RootStore, nil
}

// RootStoreHolds answers nil when a teardown of the root disk name, recorded as made in
// recorded, acts where it was made: a thin volume's, here, whether or not its volume is still
// in the pool; a volume the pool holds, whatever was recorded; and anything else in the
// store, only when the store is the one recorded (an RBD clone from before the node's root
// disks moved to a pool).
func (d *Disk) RootStoreHolds(ctx context.Context, name, recorded string) error {
	if recorded == RootStore {
		return nil
	}

	held, err := d.holds(ctx, name)
	if err != nil || held {
		return err
	}

	// ASKED WITH NO LOCK HELD: a store slow to answer holds up no volume's clone or discard.
	now, err := d.store.StoreID(ctx)
	if err != nil {
		return err
	}

	if now != recorded {
		return fmt.Errorf("thinroot: %s was made in %s, and this node's store is %s", name, recorded, now)
	}

	return nil
}

// holds says whether the registry holds the volume name, read under the lock.
func (d *Disk) holds(ctx context.Context, name string) (bool, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return false, err
	}

	_, ok := reg.Lookup(name)

	return ok, nil
}

// DiscardRoot removes the thin volume name and, if no other volume reads its origin,
// releases the origin. A name the registry does not hold is an RBD clone from before
// the node's root disks moved to a pool, or nothing, and goes to the store's discard,
// which is idempotent. Idempotent, as the provider requires.
func (d *Disk) DiscardRoot(ctx context.Context, name string) error {
	unlock, err := d.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return err
	}

	volume, ok := reg.Lookup(name)
	if !ok {
		// THE ABSENCE MADE DURABLE FIRST: a process that died between a Forget's
		// rename and its directory's flush left a removal a power loss could undo,
		// and the provider removes the jail on this answer.
		if err := reg.Sync(); err != nil {
			return err
		}

		return d.store.DiscardRoot(ctx, name)
	}

	if err := d.removeVolume(ctx, reg, volume); err != nil {
		return err
	}

	// THE VOLUME IS GONE, so the teardown has succeeded; an origin that cannot be
	// released now is released by Reclaim.
	if err := d.releaseIfUnread(ctx, reg, volume.Origin); err != nil {
		d.log.Warn("could not release an origin no volume reads; the node's next reclaim will", "origin",
			volume.Origin, "error", err)
	}

	return nil
}

// removeVolume removes a recorded volume from the pool and then its record.
func (d *Disk) removeVolume(ctx context.Context, reg *thinpool.Registry, volume thinpool.Volume) error {
	if err := d.pool.RemoveVolume(ctx, volume.ID, volume.Name); err != nil {
		return err
	}

	return reg.Forget(volume.Name)
}

// releaseIfUnread releases a recorded origin no recorded volume reads.
func (d *Disk) releaseIfUnread(ctx context.Context, reg *thinpool.Registry, origin string) error {
	for _, v := range reg.Volumes() {
		if v.Origin == origin {
			return nil
		}
	}

	if err := d.store.ReleaseOrigin(ctx, origin); err != nil {
		return err
	}

	return reg.ForgetOrigin(origin)
}

// Reclaimed is what one Reclaim released.
type Reclaimed struct {
	// Unread is the recorded origins no volume read.
	Unread []string
	// Unrecorded is the origins under the node's prefix the registry did not name.
	Unrecorded []string
}

// Reclaim releases every origin of this node no volume reads: the recorded ones no
// volume names, and the ones under its prefix the registry does not name, which a
// crash between an origin's clone and its record leaves. A listing that fails
// releases nothing it would have judged by it.
//
// VOLUMES ARE THE PROVIDER'S: each has the jail its launch claimed first, and a
// jail's teardown discards its disk, so Reclaim leaves every recorded volume alone.
func (d *Disk) Reclaim(ctx context.Context) (Reclaimed, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return Reclaimed{}, err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return Reclaimed{}, err
	}

	var (
		done     Reclaimed
		failures []error
	)

	recorded := map[string]bool{}

	for _, o := range reg.Origins() {
		recorded[o.Name] = true

		read := false
		for _, v := range reg.Volumes() {
			read = read || v.Origin == o.Name
		}

		if read {
			continue
		}

		if err := d.releaseIfUnread(ctx, reg, o.Name); err != nil {
			failures = append(failures, err)

			continue
		}

		done.Unread = append(done.Unread, o.Name)
	}

	listed, err := d.store.Origins(ctx, d.prefix)
	if err != nil {
		return done, errors.Join(append(failures, err)...)
	}

	for _, name := range listed {
		if recorded[name] {
			continue
		}

		if err := d.store.ReleaseOrigin(ctx, name); err != nil {
			failures = append(failures, err)

			continue
		}

		done.Unrecorded = append(done.Unrecorded, name)
	}

	return done, errors.Join(failures...)
}

// lock takes this process's mutex and then the lock file, waiting at most lockWait
// for another process, and answers the release.
func (d *Disk) lock(ctx context.Context) (func(), error) {
	d.mu.Lock()

	f, err := os.OpenFile(filepath.Join(d.dir, lockFile), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		d.mu.Unlock()

		return nil, fmt.Errorf("thinroot: open the volume lock: %w", err)
	}

	deadline := time.Now().Add(lockWait)

	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}

		if !errors.Is(err, syscall.EINTR) && !errors.Is(err, syscall.EWOULDBLOCK) {
			d.mu.Unlock()

			return nil, errors.Join(fmt.Errorf("thinroot: lock the volumes: %w", err), f.Close())
		}

		if ctx.Err() != nil {
			d.mu.Unlock()

			return nil, errors.Join(fmt.Errorf("thinroot: gave up waiting for the volume lock: %w", context.Cause(ctx)),
				f.Close())
		}

		if time.Now().After(deadline) {
			d.mu.Unlock()

			return nil, errors.Join(fmt.Errorf("thinroot: the volumes stayed locked by another process past %s",
				lockWait), f.Close())
		}

		time.Sleep(20 * time.Millisecond)
	}

	return func() {
		if err := f.Close(); err != nil {
			d.log.Warn("could not close the volume lock", "error", err)
		}

		d.mu.Unlock()
	}, nil
}

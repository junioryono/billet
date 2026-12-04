// Package thinroot is a Firecracker node's root disks as thin volumes on a pool it
// owns, over an origin clone of each generation in the site's Ceph store
// (ADR-033). A Disk is a firecracker.RootDisk by its methods, as the Ceph store
// is, so the provider imports neither; internal/app chooses which a node uses.
package thinroot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/thinpool"
)

// Store is what a Disk asks of the site's Ceph store: the generation questions every
// root disk answers, the origin calls, the clone a launch the pool cannot take is made
// as, and the discard and purge of the RBD clones a node made before its root disks
// moved to a pool, or while its pool could not take them.
type Store interface {
	ResolveGeneration(ctx context.Context, image, guestContract string) (string, error)
	CloneRoot(ctx context.Context, image, name string, capacity config.ByteSize) (string, error)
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
	log   *slog.Logger
	store Store
	// pool is the node's pool, or nil while it could not be proved and activated; a
	// launch the pool cannot take is made in the store (#707). Read and set under the
	// lock.
	pool   *thinpool.Pool
	dir    string
	prefix string
	// fillLimit is the fraction of the pool's data or metadata past which a launch is
	// made in the store instead.
	fillLimit float64

	// named is the pool as configured, unproved, which a disk without its pool reads
	// only through Active (its table over the configured devices) and Observe, to
	// tell whether the guests already on it lost writes; never to make anything.
	named *thinpool.Pool

	// reopen proves and activates the pool again, for a disk made without one; the
	// purge asks it at most once every reopenEvery, last at reopened.
	reopen      func(context.Context) (*thinpool.Pool, error)
	reopenEvery time.Duration
	reopenMu    sync.Mutex
	reopened    time.Time

	// mu serialises this process's calls; the lock file serialises processes, of
	// which a node can have two during a handover.
	mu sync.Mutex
}

// reopenEvery is how often a disk without its pool tries to prove and activate it
// again, and reopenBound how long one try may take.
const (
	reopenEvery = 5 * time.Minute
	reopenBound = 2 * time.Minute
)

// trimBound bounds the discard of one volume's blocks before it is removed.
const trimBound = 2 * time.Minute

// New makes a Disk of pool's volumes over store's origins, recording them under
// dir (node.state_dir), its origins named under prefix (ceph.OriginPrefixFor of the
// deployment and node), making a launch in the store instead past fillLimitPercent of
// the pool.
func New(log *slog.Logger, store Store, pool *thinpool.Pool, dir, prefix string, fillLimitPercent int) (*Disk, error) {
	if pool == nil {
		return nil, errors.New("thinroot: a disk needs a pool, or is made degraded")
	}

	d, err := newDisk(log, store, dir, prefix, fillLimitPercent)
	if err != nil {
		return nil, err
	}

	d.pool = pool

	return d, nil
}

// NewDegraded makes a Disk whose pool could not be proved or activated at the node's
// start: every launch is made in the store, a volume the registry holds is discarded
// as any is and removed once the pool is back, the guests already on named, the pool
// as configured, are judged by its status while its table is over its devices, and the
// purge asks reopen for the pool at most once a reopenEvery. It never initialises a
// pool.
func NewDegraded(log *slog.Logger, store Store, named *thinpool.Pool, dir, prefix string, fillLimitPercent int,
	reopen func(context.Context) (*thinpool.Pool, error),
) (*Disk, error) {
	if reopen == nil || named == nil {
		return nil, errors.New("thinroot: a degraded disk needs its pool as configured and a way to it")
	}

	d, err := newDisk(log, store, dir, prefix, fillLimitPercent)
	if err != nil {
		return nil, err
	}

	d.named, d.reopen, d.reopenEvery, d.reopened = named, reopen, reopenEvery, time.Now()

	return d, nil
}

func newDisk(log *slog.Logger, store Store, dir, prefix string, fillLimitPercent int) (*Disk, error) {
	switch {
	case log == nil || store == nil:
		return nil, errors.New("thinroot: a disk needs a logger and a store")
	case !filepath.IsAbs(dir):
		return nil, fmt.Errorf("thinroot: the state directory %q is not absolute", dir)
	case prefix == "":
		return nil, errors.New("thinroot: a disk needs the prefix its origins are named under")
	case fillLimitPercent < 1 || fillLimitPercent > 99:
		return nil, fmt.Errorf("thinroot: a fill limit of %d%% leaves no room or no pool", fillLimitPercent)
	}

	return &Disk{log: log, store: store, dir: dir, prefix: prefix, fillLimit: float64(fillLimitPercent) / 100}, nil
}

// ErrPoolFull is a launch the pool cannot take because it is past its fill limit, out
// of space, read-only or asking for a check: the guests already running need its room.
var ErrPoolFull = errors.New("thinroot: the root pool is too full for another root disk")

// errPoolAbsent is a launch on a disk whose pool could not be proved or activated.
var errPoolAbsent = errors.New("thinroot: the root pool could not be proved and activated at the node's start")

// roomForAnother refuses a launch the pool has no room for, or whose room cannot be
// told.
func (d *Disk) roomForAnother(ctx context.Context) error {
	if d.pool == nil {
		return errPoolAbsent
	}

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
	status, observed, err := d.observe(ctx)
	if err == nil && !observed {
		// NO POOL DEVICE, SO NO VOLUME DEVICE, which needs one: no guest can be
		// writing to a volume of this pool, and only the marks made are answered.
		return durableMarks(reg, markedVolumes(reg))
	}

	if err != nil {
		lost := markedVolumes(reg)
		if len(lost) == 0 {
			return nil, fmt.Errorf("thinroot: whether the root pool ran out of space cannot be told: %w", err)
		}

		d.log.Warn("the root pool's status cannot be read; stopping the guests it already marked", "error", err)

		return durableMarks(reg, lost)
	}

	if err := d.markIfLosing(reg, status); err != nil {
		return nil, err
	}

	return durableMarks(reg, markedVolumes(reg))
}

// observe reads the status of the disk's pool, or, on a disk without one, of the pool
// as configured once its table proves it over the configured devices; observed is
// false when no such pool device is active, which no thin volume can be without.
func (d *Disk) observe(ctx context.Context) (thinpool.Status, bool, error) {
	if d.pool != nil {
		status, err := d.pool.Observe(ctx)

		return status, err == nil, err
	}

	active, err := d.named.Active(ctx)
	if err != nil {
		// A POOL OF ITS NAME THAT CANNOT BE PROVED OVER ITS DEVICES (a dead drive's
		// links are gone) is believed only where it says its guests lost writes, the
		// direction that stops them; anything else is could not tell.
		if status, observeErr := d.named.Observe(ctx); observeErr == nil &&
			(status.OutOfSpace || status.ReadOnly || status.Failed) {
			return status, true, nil
		}

		return thinpool.Status{}, false, err
	}

	if !active {
		return thinpool.Status{}, false, nil
	}

	status, err := d.named.Observe(ctx)

	return status, err == nil, err
}

// markIfLosing marks every volume as having lost writes, durably, while status is out
// of space, read-only or failed; the caller holds the lock.
func (d *Disk) markIfLosing(reg *thinpool.Registry, status thinpool.Status) error {
	if !status.OutOfSpace && !status.ReadOnly && !status.Failed {
		return nil
	}

	marked, err := reg.MarkLostWrites()
	if err != nil {
		return err
	}

	if marked > 0 {
		d.log.Error("the root pool ran out of space or failed, so every guest on it may have lost writes and "+
			"will be stopped", "marked", marked, "out_of_space", status.OutOfSpace, "read_only", status.ReadOnly,
			"failed", status.Failed)
	}

	return nil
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

// markedVolumes is the volumes the registry marks as having lost writes, by name; a
// discarded one has no guest left to stop.
func markedVolumes(reg *thinpool.Registry) []string {
	var lost []string

	for _, v := range reg.Volumes() {
		if v.LostWrites && !v.Discarded {
			lost = append(lost, v.Name)
		}
	}

	return lost
}

// roomFor refuses a volume of sectors larger than the pool's free data: written in
// full, it would fill the pool alone.
func (d *Disk) roomFor(ctx context.Context, sectors int64) error {
	if d.pool == nil {
		return errPoolAbsent
	}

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

// PurgeTrash purges the store's trash, where released origins and the RBD clones of a
// node's earlier root disks, or of launches its pool could not take, go; then removes
// every discarded volume from the pool, its blocks discarded first; and, on a disk
// without its pool, asks for the pool again at most once a reopenEvery. It runs off
// the node's command path, as the store's purge does (#223).
func (d *Disk) PurgeTrash(ctx context.Context) (int, error) {
	reopenErr := d.reopenIfDue(ctx)

	purged, err := d.store.PurgeTrash(ctx)

	removed, removeErr := d.purgeVolumes(ctx)

	return purged + removed, errors.Join(reopenErr, err, removeErr)
}

// reopenIfDue proves and activates the pool of a disk without one, at most once a
// reopenEvery, with no lock held while it does: a launch meanwhile goes to the store.
// A try that fails is answered, so the purge says the pool is still missing.
func (d *Disk) reopenIfDue(ctx context.Context) error {
	if d.reopen == nil {
		return nil
	}

	d.reopenMu.Lock()
	if time.Since(d.reopened) < d.reopenEvery {
		d.reopenMu.Unlock()

		return nil
	}

	d.reopened = time.Now()
	d.reopenMu.Unlock()

	unlock, err := d.lock(ctx)
	if err != nil {
		return err
	}

	held := d.pool != nil
	unlock()

	if held {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, reopenBound)
	defer cancel()

	pool, err := d.reopen(ctx)
	if err != nil {
		d.log.Warn("the root pool still cannot be proved and activated; root disks stay in the site's store",
			"error", err)

		return fmt.Errorf("thinroot: the root pool still cannot be proved and activated: %w", err)
	}

	unlock, err = d.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	d.pool = pool

	d.log.Info("the root pool is proved and active again; root disks go back to it")

	return nil
}

// purgeVolumes removes every discarded volume from the pool: its blocks discarded, then
// the volume and its id, then its record, then its origin once no volume reads it.
// Nothing while the disk has no pool, whose volumes wait for it. A volume whose
// removal fails stays recorded, for the next purge.
//
// THE GUESTS ON THE POOL ARE JUDGED FIRST: a purge frees blocks, and a pool out of
// space that gets room back no longer says its guests' writes failed, so a status
// that says so marks them before anything is freed, and one that cannot be read frees
// nothing.
func (d *Disk) purgeVolumes(ctx context.Context) (int, error) {
	pool, discarded, err := d.discardedOnPool(ctx)
	if err != nil || pool == nil || len(discarded) == 0 {
		return 0, err
	}

	var (
		removed  int
		failures []error
	)

	for _, v := range discarded {
		d.trim(ctx, pool, v)

		done, err := d.removeDiscarded(ctx, pool, v)
		if err != nil {
			failures = append(failures, err)

			continue
		}

		if done {
			removed++
		}
	}

	return removed, errors.Join(failures...)
}

// discardedOnPool answers the disk's pool and its discarded volumes, once the pool's
// status has marked its guests if it says they lost writes; nothing on a disk without
// its pool.
func (d *Disk) discardedOnPool(ctx context.Context) (*thinpool.Pool, []thinpool.Volume, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return nil, nil, err
	}

	var discarded []thinpool.Volume

	for _, v := range reg.Volumes() {
		if v.Discarded {
			discarded = append(discarded, v)
		}
	}

	if d.pool == nil || len(discarded) == 0 {
		return nil, nil, nil
	}

	status, err := d.pool.Observe(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("thinroot: the root pool's status cannot be read, so no discarded volume is "+
			"removed from it: %w", err)
	}

	if err := d.markIfLosing(reg, status); err != nil {
		return nil, nil, err
	}

	return d.pool, discarded, nil
}

// trim discards a discarded volume's blocks, DiscardChunk at a time, each under the
// lock and only while the registry still names that volume discarded on that pool: a
// launch of its name, which removes the record and makes a new volume under the same
// name, waits for one chunk at most and is never trimmed. A trim that fails is said
// and stops no removal: it costs the drive's wear, never a guest's data.
func (d *Disk) trim(ctx context.Context, pool *thinpool.Pool, v thinpool.Volume) {
	for offset := int64(0); ; {
		next, done, err := d.trimChunk(ctx, pool, v, offset)
		if err != nil {
			d.log.Warn("could not discard a removed root disk's blocks; the pool frees them without telling its drive",
				"volume", v.Name, "error", err)

			return
		}

		if done {
			return
		}

		offset = next
	}
}

// trimChunk is one chunk of trim, under the lock.
func (d *Disk) trimChunk(ctx context.Context, pool *thinpool.Pool, v thinpool.Volume, offset int64) (int64, bool, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return offset, false, err
	}
	defer unlock()

	if !d.stillDiscarded(v, pool) {
		return offset, true, nil
	}

	ctx, cancel := context.WithTimeout(ctx, trimBound)
	defer cancel()

	return pool.DiscardFrom(ctx, v.ID, v.Name, offset)
}

// stillDiscarded says whether the registry still names v discarded, with its id, and
// the disk still has pool; the caller holds the lock. Another process may have purged
// it, or a launch of its name made another volume.
func (d *Disk) stillDiscarded(v thinpool.Volume, pool *thinpool.Pool) bool {
	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return false
	}

	now, ok := reg.Lookup(v.Name)

	return ok && now.Discarded && now.ID == v.ID && d.pool == pool
}

// removeDiscarded removes one discarded volume and its record, and its origin if no
// volume reads it any more, under the lock, answering whether this call removed it.
func (d *Disk) removeDiscarded(ctx context.Context, pool *thinpool.Pool, v thinpool.Volume) (bool, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return false, err
	}

	// STILL THE VOLUME DISCARDED, AND STILL THE POOL IT WAS: another process may have
	// purged it meanwhile, or this one lost its pool.
	if now, ok := reg.Lookup(v.Name); !ok || !now.Discarded || now.ID != v.ID || d.pool != pool {
		return false, nil
	}

	if err := pool.RemoveVolume(ctx, v.ID, v.Name); err != nil {
		return false, err
	}

	if err := reg.Forget(v.Name); err != nil {
		return false, err
	}

	if err := d.releaseIfUnread(ctx, reg, v.Origin); err != nil {
		d.log.Warn("could not release an origin no volume reads; the node's next reclaim will", "origin",
			v.Origin, "error", err)
	}

	return true, nil
}

// CloneRoot makes the thin volume name over generation's origin, of capacity or the
// origin's size if larger, and answers its device; or, where the pool cannot take it
// (absent, past its fill limit, out of space, failed, its fill unreadable, or too small
// for the volume), makes it as an RBD clone in the store, and records that it did
// (#707): a node keeps its capacity while its pool cannot, and its OSDs take that
// launch's writes as they did before the pool.
//
// RECORDED BEFORE IT IS MADE (the registry's Reserve, or for a clone in the store the
// store's id in clonesFile), so a node that restarts finds it and a teardown discards
// it where it is; an origin is recorded only after it is made, and one a crash left
// unrecorded is released by Reclaim. The origin's device is held open until the
// volume holds it, so its number cannot go to another image in between.
func (d *Disk) CloneRoot(ctx context.Context, generation, name string, capacity config.ByteSize) (string, error) {
	if capacity < 0 {
		return "", fmt.Errorf("thinroot: root disk %s cannot have a negative capacity, got %s", name, capacity)
	}

	device, reason, err := d.cloneOnPool(ctx, generation, name, capacity)
	if reason == "" {
		return device, err
	}

	d.log.Warn("the root pool cannot take a root disk, so it is made in the site's store", "name", name,
		"reason", reason, "error", err)

	return d.cloneInStore(ctx, generation, name, capacity, reason)
}

// The reasons a launch is made in the store, as its record names them.
const (
	FallbackUnavailable = "unavailable"
	FallbackFull        = "full"
	FallbackUnreadable  = "unreadable"
)

// fallbackReason is the reason a launch the pool refused with err is made in the
// store.
func fallbackReason(err error) string {
	switch {
	case errors.Is(err, errPoolAbsent):
		return FallbackUnavailable
	case errors.Is(err, ErrPoolFull):
		return FallbackFull
	default:
		return FallbackUnreadable
	}
}

// cloneInStore makes name as an RBD clone in the store, the store's id recorded for it
// first, and records the launch made there once the clone is; an origin the pool's
// attempt left unread is released.
func (d *Disk) cloneInStore(
	ctx context.Context, generation, name string, capacity config.ByteSize, reason string,
) (string, error) {
	// ASKED WITH NO LOCK HELD: a store slow to answer holds up no volume's clone or
	// discard.
	store, err := d.store.StoreID(ctx)
	if err != nil {
		return "", fmt.Errorf("thinroot: the store %s would be made in cannot be named, so it is not made: %w", name,
			err)
	}

	if err := d.noteClone(ctx, name, store); err != nil {
		return "", err
	}

	device, err := d.store.CloneRoot(ctx, generation, name, capacity)
	if err != nil {
		return "", err
	}

	unlock, err := d.lock(ctx)
	if err != nil {
		d.log.Warn("could not record a root disk made in the store instead of the pool", "error", err)

		return device, nil
	}
	defer unlock()

	if err := d.recordFallback(reason); err != nil {
		d.log.Warn("could not record a root disk made in the store instead of the pool", "error", err)
	}

	if reg, err := thinpool.OpenRegistry(d.dir); err == nil {
		for _, o := range reg.Origins() {
			if err := d.releaseIfUnread(ctx, reg, o.Name); err != nil {
				d.log.Warn("could not release an origin no volume reads; the node's next reclaim will", "origin",
					o.Name, "error", err)
			}
		}
	}

	return device, nil
}

// cloneOnPool makes the volume on the pool, or answers why the pool cannot take it,
// with nothing of the launch's left on the pool; an error with no reason is a launch
// that failed.
func (d *Disk) cloneOnPool(
	ctx context.Context, generation, name string, capacity config.ByteSize,
) (string, string, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return "", "", err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return "", "", err
	}

	// A RECORD OF THIS NAME IS A LAUNCH A CRASH CUT SHORT, or one discarded, which no
	// guest uses: the provider claims a lease's jail before it asks for the disk and
	// refuses a jail that exists. Its volume, if any, is removed and made again, on
	// any pool that can still remove one (one out of data space can); and while the
	// pool cannot remove it, the launch is refused rather than made in the store,
	// whose clone a later discard, finding the record, would mark rather than reach.
	if stale, ok := reg.Lookup(name); ok {
		if d.pool == nil {
			return "", "", fmt.Errorf("thinroot: %s's record from an earlier launch waits on the pool, which cannot "+
				"be used now: %w", name, errPoolAbsent)
		}

		if err := d.removeVolume(ctx, reg, stale); err != nil {
			return "", "", fmt.Errorf("thinroot: %s's record from an earlier launch cannot be removed, so it is not "+
				"launched again: %w", name, err)
		}
	}

	if err := d.roomForAnother(ctx); err != nil {
		return "", fallbackReason(err), err
	}

	origin, err := d.originFor(ctx, reg, generation)
	if err != nil {
		return "", "", err
	}

	held, err := d.store.MapOrigin(ctx, generation, origin)
	if err != nil {
		return "", "", err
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
		return "", fallbackReason(err), err
	}

	if err := d.roomFor(ctx, sectors); err != nil {
		return "", fallbackReason(err), err
	}

	volume, err := reg.Reserve(name, origin)
	if err != nil {
		return "", "", err
	}

	err = d.pool.CreateVolume(ctx, volume.ID, name, held.Path, sectors)

	// AND ONCE MORE AFTER THE VOLUME: a pool that filled while it was made gives no
	// root disk, since the guest's first writes would fail.
	var room error
	if err == nil {
		room = d.roomForAnother(ctx)
	}

	if err != nil || room != nil {
		// THE RECORD GOES ONLY WITH THE VOLUME: a failure can leave the thin id in
		// the pool (CreateVolume joins its deletion's failure), and a record that
		// went first would leave it to nobody. The removal is idempotent; one that
		// fails keeps the record for the jail's teardown.
		cleanupCtx := context.WithoutCancel(ctx)
		if removeErr := d.removeVolume(cleanupCtx, reg, volume); removeErr != nil {
			return "", "", errors.Join(err, room, removeErr)
		}

		if err != nil {
			return "", "", err
		}

		return "", fallbackReason(room), room
	}

	if err := d.endFallback(); err != nil {
		d.log.Warn("could not clear the record of root disks made in the store", "error", err)
	}

	return "/dev/mapper/" + name, "", nil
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
// A launch the pool cannot take is made in the store instead, which RootStoreOf names
// once it is made.
func (d *Disk) RootStoreID(context.Context) (string, error) {
	return RootStore, nil
}

// RootStoreOf names where the root disk name was made: this node's pool, for a volume
// the registry holds and no discard has moved out of use; the store recorded for it,
// for a launch made there because the pool could not take it (#707); and the store
// for anything else.
func (d *Disk) RootStoreOf(ctx context.Context, name string) (string, error) {
	held, noted, err := d.holds(ctx, name)
	if err != nil {
		return "", err
	}

	switch {
	case held:
		return RootStore, nil
	case noted != "":
		return noted, nil
	}

	return d.store.StoreID(ctx)
}

// RootStoreHolds answers nil when a teardown of the root disk name, recorded as made in
// recorded, acts where it was made: a thin volume's, here, whether or not its volume is
// still in the pool, unless a clone of its name was made in a store that is no longer
// this node's (a launch made there because the pool could not take it, whose jail
// still says the pool); a volume the pool holds, whatever was recorded; and anything
// else in the store, only when the store is the one recorded (an RBD clone from before
// the node's root disks moved to a pool, or made while its pool could not take it).
func (d *Disk) RootStoreHolds(ctx context.Context, name, recorded string) error {
	held, noted, err := d.holds(ctx, name)
	if err != nil {
		return err
	}

	if held || (recorded == RootStore && noted == "") {
		return nil
	}

	if recorded == RootStore {
		recorded = noted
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

// holds says whether the registry holds the volume name, not discarded, and in which
// store a clone of the name was recorded as made, read under the lock.
func (d *Disk) holds(ctx context.Context, name string) (bool, string, error) {
	unlock, err := d.lock(ctx)
	if err != nil {
		return false, "", err
	}
	defer unlock()

	reg, err := thinpool.OpenRegistry(d.dir)
	if err != nil {
		return false, "", err
	}

	clones, err := readClones(d.dir)
	if err != nil {
		return false, "", err
	}

	v, ok := reg.Lookup(name)

	return ok && !v.Discarded, clones[name], nil
}

// DiscardRoot moves the root disk name out of use. A thin volume is marked discarded,
// durably, for the purge to discard its blocks and remove it, as a store's discard
// moves a clone to its trash (#223), and as a volume whose pool cannot be used waits
// for it. Anything else is an RBD clone, from before the node's root disks moved to a
// pool or made while its pool could not take it, or nothing, and goes to the store's
// discard, which is idempotent; and so does a name whose volume a discard already
// marked, since a clone of the name may have been made in the store since. A clone
// recorded as made in the store has its record dropped once the store discarded it.
// Idempotent, as the provider requires.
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

	clones, err := readClones(d.dir)
	if err != nil {
		return err
	}

	// THE MARK IS THE THIN VOLUME'S DISCARD: the provider asks only once the guest is
	// proved gone.
	volume, ok := reg.Lookup(name)
	if ok && !volume.Discarded {
		if err := reg.MarkDiscarded(volume.Name); err != nil {
			return err
		}

		if _, noted := clones[name]; !noted {
			return nil
		}
	}

	// THE ABSENCE MADE DURABLE FIRST: a process that died between a Forget's rename
	// and its directory's flush left a removal a power loss could undo, and the
	// provider removes the jail on this answer.
	if !ok {
		if err := reg.Sync(); err != nil {
			return err
		}
	}

	if err := d.store.DiscardRoot(ctx, name); err != nil {
		return err
	}

	if _, noted := clones[name]; !noted {
		return nil
	}

	delete(clones, name)

	return writeClones(d.dir, clones)
}

// recordLimit bounds what this package reads of its records: a record larger is
// refused, never cut.
const recordLimit = 4 << 20

// clonesFile is the record, under the state directory, of the root disks made in the
// store because the pool could not take them, by name, with the store each was made
// in: written before the clone, so a teardown finds where it is even when the jail
// still says the pool, and dropped once the store discarded it.
const clonesFile = "root-store-clones.json"

// clonesState is clonesFile's contents.
type clonesState struct {
	Clones *map[string]string `json:"clones"`
}

// readClones reads the record of clones made in the store: none written is none, and
// one that cannot be read is an error, never none.
func readClones(dir string) (map[string]string, error) {
	data, err := regularfile.ReadFile(filepath.Join(dir, clonesFile), recordLimit, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}

	if err != nil {
		return nil, fmt.Errorf("thinroot: read the record of root disks made in the store: %w", err)
	}

	var state clonesState
	if err := json.Unmarshal(data, &state); err != nil || state.Clones == nil {
		return nil, fmt.Errorf("thinroot: the record of root disks made in the store %s is not readable",
			filepath.Join(dir, clonesFile))
	}

	for name, store := range *state.Clones {
		if name == "" || store == "" || store == RootStore {
			return nil, fmt.Errorf("thinroot: the record of root disks made in the store names %q in %q", name, store)
		}
	}

	return *state.Clones, nil
}

// writeClones installs the record of clones made in the store, durably; the caller
// holds the lock.
func writeClones(dir string, clones map[string]string) error {
	data, err := json.MarshalIndent(clonesState{Clones: &clones}, "", "  ")
	if err != nil {
		return err
	}

	_, err = (durablefile.Installer{}).Install(dir, clonesFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(data, '\n'))

		return err
	})

	return err
}

// noteClone records that name is about to be made in store, before it is; a clone of
// the name recorded in another store is refused, since its record is the only thing
// that says where that one is.
func (d *Disk) noteClone(ctx context.Context, name, store string) error {
	unlock, err := d.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	clones, err := readClones(d.dir)
	if err != nil {
		return err
	}

	switch clones[name] {
	case store:
		return (durablefile.Installer{}).SyncDirectory(d.dir)
	case "":
	default:
		return fmt.Errorf("thinroot: %s was made in %s, and this node's store is %s, so it is not made again here",
			name, clones[name], store)
	}

	clones[name] = store

	return writeClones(d.dir, clones)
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

// fallbackFile is the record, under the state directory, of the launches made in the
// store because the pool could not take them, since the last one it did.
const fallbackFile = "root-pool-fallback.json"

// fallbackPath is the record of launches made in the store under the state directory dir.
func fallbackPath(dir string) string { return filepath.Join(dir, fallbackFile) }

// Fallback is the record of root disks made in the store because the pool could not
// take them: the reason the last one gave, when the first and the last were made,
// and how many there were, since the last launch the pool took. `billet check`, the
// node's metrics and the host role's alert read it (#707).
type Fallback struct {
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
	Last   time.Time `json:"last"`
	Count  int       `json:"count"`
}

// ReadFallback reads the record under dir: none, the record, or an error for one that
// is there and cannot be read, which is could not tell, never none.
func ReadFallback(dir string) (Fallback, bool, error) {
	data, err := regularfile.ReadFile(fallbackPath(dir), recordLimit, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return Fallback{}, false, nil
	}

	if err != nil {
		return Fallback{}, false, fmt.Errorf("thinroot: read the record of root disks made in the store: %w", err)
	}

	var f Fallback
	if err := json.Unmarshal(data, &f); err != nil || f.Count < 1 || f.Since.IsZero() || f.Last.Before(f.Since) ||
		(f.Reason != FallbackUnavailable && f.Reason != FallbackFull && f.Reason != FallbackUnreadable) {
		return Fallback{}, false, fmt.Errorf("thinroot: the record of root disks made in the store is not one")
	}

	return f, true, nil
}

// recordFallback adds one launch made in the store to the record, durably; the caller
// holds the lock. A record that cannot be read is left as it is, never started again,
// so the count and its start are never shown as fewer than they were.
func (d *Disk) recordFallback(reason string) error {
	now := time.Now().UTC()

	f, ok, err := ReadFallback(d.dir)
	if err != nil {
		return err
	}

	if !ok {
		f = Fallback{Since: now}
	}

	f.Reason, f.Last = reason, now
	f.Count++

	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}

	_, err = (durablefile.Installer{}).Install(d.dir, fallbackFile, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(data, '\n'))

		return err
	})

	return err
}

// endFallback removes the record once a launch is on the pool again; the caller holds
// the lock.
func (d *Disk) endFallback() error {
	err := os.Remove(fallbackPath(d.dir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	return (durablefile.Installer{}).SyncDirectory(d.dir)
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

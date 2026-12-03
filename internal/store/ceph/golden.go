package ceph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"
	"time"
)

// GoldenPrefix begins the name of every golden's system disk in the cache pool.
//
// A NAME OF ITS OWN, so nothing that sweeps the cache pool takes a golden for one
// of its own: the trash purge deletes only `billet-*` root disks, `cache-*` volumes
// and goldens a reclaim moved to the trash (goldenTrashName), and the orphan report
// keeps a name billet does not give its volumes.
const GoldenPrefix = "golden-"

// ErrNoSuchGolden is a golden system disk, or its generation, that is not in the
// cache pool.
var ErrNoSuchGolden = errors.New("the golden's system disk or its generation is not in the cache pool")

// ErrGoldenOpen is a golden a reclaim refused because something has its disk open, or
// its builder's root disk is back in the pool: a reason to ask again later, apart from
// an answer that could not tell.
var ErrGoldenOpen = errors.New("the golden is still open, or its build may run again")

// ErrGenerationTaken is a generation a publication found already on its builder's clone
// (`snap create` exiting 17): not the publication's, which neither undoes nor names it.
var ErrGenerationTaken = errors.New("the generation was already on the builder's root disk")

// ErrGoldenRetired is a golden name a reclaim retired, which is never published again:
// its build is captured under a new lease.
var ErrGoldenRetired = errors.New("the golden's name was retired by a reclaim")

// goldenMetaPrefix begins the metadata a golden's disk carries about who published
// it, and goldenMetaKeys are the keys after it a publication may write.
const goldenMetaPrefix = "billet.golden."

var goldenMetaKeys = []string{"deployment", "node", "snapshot", "scope", "builder"}

// maxGoldenMeta bounds one metadata value.
const maxGoldenMeta = 256

// PublishRoot makes the root disk clone name the system disk of golden, writes meta
// on it (who published it: deployment, node, snapshot, scope and builder), and
// answers the generation a restore clones, written golden@generation.
//
// IN PLACE, NOT COPIED. The clone is snapshotted as a generation and renamed to the
// golden's name, which keeps it a copy-on-write child of the generation it was
// cloned from and costs two rbd calls (about 2 s on the reference node,
// 2026-10-21), where copying a golden out of the cache pool costs its whole size:
// 80 GiB, fully allocated, for the reference deployment's image.
//
// WHILE IT IS STILL MAPPED, which is the case it exists for: the guest is paused
// and its VMM holds the device open. Measured on the reference node (2026-10-21,
// Ceph 20.2): a rename of a mapped, open clone succeeds, the kernel keeps the name
// it mapped (`rbd device list` and sysfs still give the old one), so the builder's
// teardown unmaps the device by its old name as before and then finds no clone to
// discard, and a fork of the generation holds the builder's disk byte for byte. And
// the metadata, measured on the same node (2026-11-30, Ceph 20.2.0): `image-meta set`
// on the renamed golden, mapped, held open and written by the kernel client that
// holds its exclusive lock, answered in 80 ms, the device stayed writable and no
// client was blocklisted.
//
// THE METADATA IS WHAT A RECLAIM IS SCOPED BY (ReclaimGolden): several deployments
// can share a cache pool, and a golden whose metadata does not name the deployment
// asking is never reclaimed by it.
//
// THE CALLER FLUSHES FIRST. A guest's writes reach the device through the host's
// page cache, and Firecracker's default cache type never asks the host to flush
// them, so the caller fsyncs the mapped device before this snapshots it.
//
// THE CALLER NAMES THE GENERATION (FreeGeneration), AND RECORDS IT BEFORE ASKING
// (#1267): a `snap create` whose answer was lost, cut short by a context, a killed
// process or a client that timed out after the cluster applied it, leaves a snapshot
// on the builder's clone that only that record can name, so the builder's teardown
// removes it by that exact name (RemoveRootGeneration) before the clone goes.
func (c *Client) PublishRoot( //nolint:nonamedreturns // the deferred release of the generation lock reports through the return value
	ctx context.Context, name, golden, generation string, meta map[string]string,
) (ref string, err error) {
	if err := checkBuilderClone(name); err != nil {
		return "", err
	}

	if err := checkCaptureGeneration(generation); err != nil {
		return "", err
	}

	if err := checkGoldenName(golden); err != nil {
		return "", err
	}

	if err := checkGoldenMeta(meta); err != nil {
		return "", err
	}

	// ONE BUILDER THROUGHOUT: its clone, the golden named for it and the builder its
	// metadata records, so a publication cannot snapshot one disk under another's name.
	lease := strings.TrimPrefix(name, "billet-")
	if golden != GoldenPrefix+lease || meta["builder"] != lease {
		return "", fmt.Errorf("ceph: %s, %s and the builder %s are not one builder's", name, bounded(golden),
			bounded(meta["builder"]))
	}

	if err := c.GoldenNameFree(ctx, golden); err != nil {
		return "", err
	}

	// UNDER THE GENERATION LOCK, WHICH A REAP HOLDS WHILE IT REMOVES GENERATIONS, the
	// clone's own generation is proved still there before the clone takes a golden's
	// name: a reap that read the clones while this was still a builder's would remove
	// it otherwise, and with it the kernel pairing every restore of the golden reads.
	//
	// THE WAIT IS BOUNDED, since the caller's guest is paused through it: a reap's
	// removals take seconds, and one stuck past generationLockWait is not waited out.
	lockCtx, cancelLock := context.WithTimeout(ctx, generationLockWait)
	lock, err := c.takeGoldenLock(lockCtx, c.generationLock(), generationLockStaleAfter, generationLockRetry,
		generationLockRetry, c.announceWaiting)

	cancelLock()
	c.withdrawWaiting(ctx)

	if err != nil {
		return "", err
	}

	// A RELEASE THAT FAILS FAILS NOTHING THAT SUCCEEDED: it already gives up the cookie,
	// which the stale bound recovers, and an error here after the rename would leave the
	// caller holding a golden it was told was not published, which nothing withdraws.
	defer func() {
		if releaseErr := c.releaseGoldenLock(ctx, lock); releaseErr != nil && err != nil {
			err = errors.Join(err, fmt.Errorf("ceph: release the generation lock: %w", releaseErr))
		}
	}()

	if err := c.sourceGenerationLive(ctx, c.cfg.CachePool+"/"+name); err != nil {
		return "", err
	}

	clone := c.cfg.CachePool + "/" + name
	disk := c.cfg.CachePool + "/" + golden

	// THE GENERATION FIRST, on the clone: a rename that succeeds then carries it, and
	// one that fails is undone, so the builder's teardown finds the clone as it left it.
	//
	// A FAILURE IS NOT PROOF NOTHING HAPPENED: a command cut short by its context can
	// have taken effect in the cluster. So each failure undoes what it may have done,
	// on a context of its own, since the usual reason it failed is that the caller's
	// ended: a snapshot that may exist is removed, and a rename that may have happened
	// is renamed back from whichever name holds the clone (WithdrawRoot). Each undo is
	// tried undoAttempts times before it is reported.
	if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "create",
		clone+"@"+generation)...); err != nil {
		// A SNAPSHOT THAT WAS THERE BEFORE IS NOT THIS CREATE'S TO UNDO: it is another
		// attempt's, which its own record names and its teardown removes. Judged on rbd's
		// own exit status, before anything of billet's is said beside it.
		taken := isFileExists(err)

		err = fmt.Errorf("ceph: snapshot the root disk %s as %s as client.%s: %w",
			clone, generation, c.cfg.User, err)

		if taken {
			return "", fmt.Errorf("%w: %w", ErrGenerationTaken, err)
		}

		if rmErr := c.undo(ctx, func(ctx context.Context) error {
			return c.removeSnapshot(ctx, clone+"@"+generation)
		}); rmErr != nil {
			return "", fmt.Errorf("%w (and the snapshot it may have made could not be removed, so the "+
				"builder's discard may leave the clone in the trash: %w)", err, rmErr)
		}

		return "", err
	}

	withdraw := func(err error) error {
		if undoErr := c.WithdrawRoot(ctx, golden+"@"+generation, name); undoErr != nil {
			return fmt.Errorf("%w (and it could not be undone, so %s may hold the builder's disk with "+
				"nothing naming it: %w)", err, disk, undoErr)
		}

		return err
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("rename", clone, disk)...); err != nil {
		return "", withdraw(fmt.Errorf("ceph: rename %s to %s as client.%s: %w", clone, disk, c.cfg.User, err))
	}

	// IN A FIXED ORDER, so a failure partway is the same failure every time.
	for _, key := range goldenMetaKeys {
		value, ok := meta[key]
		if !ok || value == "" {
			continue
		}

		if _, err := c.rbdCmd(ctx, false, noBlocklist("image-meta", "set", disk, goldenMetaPrefix+key,
			value)...); err != nil {
			return "", withdraw(fmt.Errorf("ceph: record who published %s as client.%s: %w", disk, c.cfg.User,
				err))
		}
	}

	return golden + "@" + generation, nil
}

// isFileExists reports whether rbd refused because the name was already taken: `rbd snap
// create` of a snapshot the image already has exits 17, EEXIST, saying `failed to create
// snapshot: (17) File exists` (measured 2026-12-02, Ceph 20.2.0). Its exit status alone,
// since the message is matched by text that a pool or a client's name could also hold.
func isFileExists(err error) bool {
	return exitedWith(err, int(syscall.EEXIST))
}

// NameGeneration is the name of the generation a capture at would publish its
// builder's root disk under: the store's grammar (ParseGeneration), which a caller
// records before PublishRoot is asked to create it.
func (c *Client) NameGeneration(at time.Time) string {
	return GenerationPrefix + at.UTC().Format(GenerationLayout)
}

// maxGenerationTries bounds the seconds FreeGeneration steps past a name the clone holds.
const maxGenerationTries = 60

// FreeGeneration is the generation a capture at at names for the builder's clone name:
// NameGeneration's, or the next second's while the clone's own listing holds that name,
// so a name a capture records and its teardown removes is never one that was there
// before it (#1267). A listing that cannot be read is could-not-tell, and names nothing.
func (c *Client) FreeGeneration(ctx context.Context, name string, at time.Time) (string, error) {
	if err := checkBuilderClone(name); err != nil {
		return "", err
	}

	clone := c.cfg.CachePool + "/" + name

	out, err := c.rbdCmd(ctx, true, "snap", "ls", clone)
	if err != nil {
		return "", fmt.Errorf("ceph: list the snapshots of %s to name its generation: %w", clone, err)
	}

	var snaps []*snapshot
	if err := json.Unmarshal(trimSpace(out), &snaps); err != nil || snaps == nil ||
		slices.ContainsFunc(snaps, func(s *snapshot) bool { return s == nil || s.Name == "" }) {
		return "", fmt.Errorf("ceph: %s did not answer with a json snapshot list for %s", c.bin, clone)
	}

	for i := range maxGenerationTries {
		generation := c.NameGeneration(at.Add(time.Duration(i) * time.Second))
		if !slices.ContainsFunc(snaps, func(s *snapshot) bool { return s.Name == generation }) {
			return generation, nil
		}
	}

	return "", fmt.Errorf("ceph: %s holds a generation for each of the %d seconds from %s", clone,
		maxGenerationTries, c.NameGeneration(at))
}

// RemoveRootGeneration removes the snapshot generation from the root disk clone
// name, by that exact name: what a capture whose `snap create` lost its answer may
// have left on its builder's clone (#1267). An absent clone, one a publication renamed
// to its golden's name, and an absent snapshot are each nothing left to remove.
//
// ONLY A BUILDER'S ROOT DISK CLONE, NEVER A GOLDEN'S DISK OR ANY OTHER IMAGE: the name
// is a `billet-<lease>` clone, so the generation a published golden carries, which
// every restore of it clones, is never reached through it.
//
// ABSENCE ONLY ON A LISTING'S PROOF. rbd answers ENOENT for more than an absent clone or
// snapshot (a keyring it cannot find, an image it lists and cannot open), and the
// teardown discards the clone and lets its jail go on this answer, so a removal that
// says "not there" is believed only once the clone's own snapshot listing, or the pool's
// listing of images, says so.
func (c *Client) RemoveRootGeneration(ctx context.Context, name, generation string) error {
	if err := checkBuilderClone(name); err != nil {
		return err
	}

	if err := checkCaptureGeneration(generation); err != nil {
		return err
	}

	clone := c.cfg.CachePool + "/" + name

	_, err := c.rbdCmd(ctx, false, noBlocklist("snap", "rm", clone+"@"+generation)...)
	if err == nil {
		return nil
	}

	if !isNoSuchFile(err) {
		return fmt.Errorf("ceph: remove the generation %s@%s as client.%s: %w", clone, generation, c.cfg.User, err)
	}

	return c.generationProvedAbsent(ctx, name, generation, err)
}

// generationProvedAbsent answers nil only when a listing proves the generation is not on
// the clone name: its snapshot listing leaves it out, or, the clone failing to open, the
// pool's image listing leaves out the clone. Anything else is the removal's could-not-
// tell, said with why.
func (c *Client) generationProvedAbsent(ctx context.Context, name, generation string, removal error) error {
	clone := c.cfg.CachePool + "/" + name

	out, err := c.rbdCmd(ctx, true, "snap", "ls", clone)
	if err == nil {
		var snaps []*snapshot

		// EVERY ENTRY NAMED: one this cannot read could be the generation.
		if err := json.Unmarshal(trimSpace(out), &snaps); err != nil || snaps == nil ||
			slices.ContainsFunc(snaps, func(s *snapshot) bool { return s == nil || s.Name == "" }) {
			return fmt.Errorf("ceph: %s did not answer with a json snapshot list for %s, so whether its generation "+
				"%s is gone could not be told (its removal answered: %w)", c.bin, clone, generation, removal)
		}

		if slices.ContainsFunc(snaps, func(s *snapshot) bool { return s.Name == generation }) {
			return fmt.Errorf("ceph: %s@%s is still there though its removal answered: %w", clone, generation,
				removal)
		}

		// AND NO PURGE'S CLAIM OF THE CLONE STILL HOLDS IT (#1282): an image a relaunch made
		// again under the name says nothing of the one a claim took.
		return c.noClaimHolds(ctx, name, generation, removal)
	}

	images, listErr := c.cacheImages(ctx)
	if listErr != nil {
		return fmt.Errorf("ceph: whether %s@%s is gone could not be told: its removal answered %w, its listing "+
			"%w, and the pool's %w", clone, generation, removal, err, listErr)
	}

	// AND NO PURGE'S CLAIM OF IT CARRYING THE GENERATION (#1282).
	if held, claimErr := c.claimCarries(ctx, images, name, generation); slices.Contains(images, name) || held ||
		claimErr != nil {
		return fmt.Errorf("ceph: %s is in the pool and its snapshots could not be listed, so whether %s is gone "+
			"could not be told: %w", clone, generation, err)
	}

	// NOR IN THE TRASH, which the pool's listing leaves out: a clone moved there may still
	// carry the generation, and its teardown is not over while it might. A Destroy asked
	// again after its discard succeeded waits here for the purge to delete the entry, and
	// one whose clone still carries a generation keeps its jail until a person settles it.
	trashed, trashErr := c.trashEntries(ctx)
	if trashErr != nil {
		return fmt.Errorf("ceph: whether %s@%s is gone could not be told: its listing answered %w, and the "+
			"trash's %w", clone, generation, err, trashErr)
	}

	if trashHolds(trashed, name) {
		return fmt.Errorf("ceph: %s is in the trash, so whether %s is still on it could not be told here: %w", clone,
			generation, err)
	}

	// AND THE POOL ONCE MORE: a clone restored from the trash between the two listings is
	// in neither, and one move back into the pool cannot also leave this listing. (A clone
	// a person restores and moves back to the trash again between these listings is not
	// seen; the teardown's own discard moves nothing back while it holds the lease.)
	again, listErr := c.cacheImages(ctx)
	if listErr != nil {
		return fmt.Errorf("ceph: whether %s@%s is gone could not be told: the pool's second listing %w", clone,
			generation, listErr)
	}

	if held, claimErr := c.claimCarries(ctx, again, name, generation); slices.Contains(again, name) || held ||
		claimErr != nil {
		return fmt.Errorf("ceph: %s came back into the pool while its absence was read, so whether %s is gone "+
			"could not be told: %w", clone, generation, err)
	}

	// AND THE TRASH ONCE MORE (#1282): a purge's claim of it, restored after the first trash
	// listing and returned before the second pool listing, is in neither of those, and back here.
	trashedAgain, trashErr := c.trashEntries(ctx)
	if trashErr != nil {
		return fmt.Errorf("ceph: whether %s@%s is gone could not be told: the trash's second listing %w", clone,
			generation, trashErr)
	}

	if trashHolds(trashedAgain, name) {
		return fmt.Errorf("ceph: %s came back into the trash while its absence was read, so whether %s is gone "+
			"could not be told: %w", clone, generation, err)
	}

	return nil
}

// noClaimHolds answers nil only when no purge's claim of the clone name, in the pool carrying
// generation or anywhere in the trash, could still hold it; a listing that cannot be read is
// could-not-tell.
func (c *Client) noClaimHolds(ctx context.Context, name, generation string, removal error) error {
	images, err := c.cacheImages(ctx)
	if err != nil {
		return fmt.Errorf("ceph: whether a claim of %s holds %s could not be told: %w (its removal answered: %w)",
			name, generation, err, removal)
	}

	if held, err := c.claimCarries(ctx, images, name, generation); held || err != nil {
		return fmt.Errorf("ceph: a claim of %s in the pool may hold %s: %w (its removal answered: %w)", name,
			generation, err, removal)
	}

	trashed, err := c.trashEntries(ctx)
	if err != nil {
		return fmt.Errorf("ceph: whether a claim of %s holds %s could not be told: %w (its removal answered: %w)",
			name, generation, err, removal)
	}

	names := make([]string, 0, len(trashed))
	for _, e := range trashed {
		names = append(names, e.Name)
	}

	if claimedIn(names, name) {
		return fmt.Errorf("ceph: a claim of %s is in the trash, so whether %s is still on it could not be told "+
			"(its removal answered: %w)", name, generation, removal)
	}

	return nil
}

// trashHolds reports whether the trash holds the clone name, under its own name or as any
// purge's claim of it (#1282).
func trashHolds(entries []cacheTrashImage, name string) bool {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name)
	}

	return slices.Contains(names, name) || claimedIn(names, name)
}

// checkBuilderClone refuses a name that is not a builder's root disk clone,
// `billet-<lease id>`: all a capture snapshots and publishes, and all its teardown may
// remove a generation from.
func checkBuilderClone(name string) error {
	if lease, ok := strings.CutPrefix(name, "billet-"); !ok || !isLeaseID(lease) {
		return fmt.Errorf("ceph: %s is not a builder's root disk", bounded(name))
	}

	return nil
}

// checkCaptureGeneration refuses a name that is not a generation as NameGeneration
// writes one: the store's grammar, to the second (ParseGeneration also reads a
// fraction of a second, which no capture names).
func checkCaptureGeneration(generation string) error {
	if g, ok := ParseGeneration(generation); !ok || GenerationPrefix+g.Built.Format(GenerationLayout) != generation {
		return fmt.Errorf("ceph: %s is not a generation's name", bounded(generation))
	}

	return nil
}

// checkGoldenMeta refuses metadata a publication could not write as it is: a key it
// does not know, a value that is too long or not printable ASCII, a value that begins
// with a dash (rbd would read it as an option) or a space, or no deployment or builder,
// which a reclaim is scoped by.
func checkGoldenMeta(meta map[string]string) error {
	for key, value := range meta {
		if !slices.Contains(goldenMetaKeys, key) {
			return fmt.Errorf("ceph: %s is not something a golden's disk records", bounded(key))
		}

		if len(value) > maxGoldenMeta {
			return fmt.Errorf("ceph: a golden's %s is %d bytes, more than %d", key, len(value), maxGoldenMeta)
		}

		if value != "" && (value[0] == '-' || value[0] == ' ') {
			return fmt.Errorf("ceph: a golden's %s begins with %q, which rbd cannot carry as it is", key,
				value[0])
		}

		for i := range len(value) {
			if b := value[i]; b < 0x20 || b > 0x7e {
				return fmt.Errorf("ceph: a golden's %s holds byte %#x, and its metadata is printable ASCII",
					key, b)
			}
		}
	}

	for _, required := range []string{"deployment", "builder"} {
		if meta[required] == "" {
			return fmt.Errorf("ceph: a golden's disk must record its %s, which a reclaim is scoped by", required)
		}
	}

	return nil
}

// undoAttempts is how many times an undo of a half-done publication is tried, and
// undoBackoff the wait before the second try, doubled before each later one. An undo
// is the cleanup of a publication that already failed, usually because a command was
// cut short, and a second command a moment later is the cheapest way to tell a
// passing failure from one that leaves a disk behind.
const (
	undoAttempts = 3
	undoBackoff  = time.Second
)

// undo runs fn until it succeeds or undoAttempts have failed, each on a context of
// its own (the caller's has usually ended, which is why there is something to undo)
// and each command still bounded by rbdCmd, and answers the last failure.
func (c *Client) undo(ctx context.Context, fn func(context.Context) error) error {
	ctx = context.WithoutCancel(ctx)

	var err error

	for attempt := range undoAttempts {
		if attempt > 0 {
			c.undoPause(ctx, c.undoBackoff<<(attempt-1))
		}

		if err = fn(ctx); err == nil {
			return nil
		}
	}

	return fmt.Errorf("after %d attempts: %w", undoAttempts, err)
}

// undoPause waits d between undo attempts; a test sets undoBackoff to zero.
func (c *Client) undoPause(ctx context.Context, d time.Duration) {
	if d > 0 {
		sleepFor(ctx, d)
	}
}

// WithdrawRoot undoes a PublishRoot whose golden was never published: it renames
// the golden's disk back to the clone name it was published from and removes the
// generation, so the builder's teardown discards the clone as it does any other.
// Tried undoAttempts times, on a context of its own, since its callers are undoing a
// publication whose context has usually ended.
//
// IDEMPOTENT ON THE RENAME, which a retry after a partial withdrawal meets: a golden
// already gone with the clone back under its name is a rename already done.
func (c *Client) WithdrawRoot(ctx context.Context, ref, name string) error {
	golden, generation, err := splitGolden(ref)
	if err != nil {
		return err
	}

	if err := checkCloneName(name); err != nil {
		return err
	}

	return c.undo(ctx, func(ctx context.Context) error {
		return c.withdrawOnce(ctx, golden, generation, name)
	})
}

func (c *Client) withdrawOnce(ctx context.Context, golden, generation, name string) error {
	disk := c.cfg.CachePool + "/" + golden
	clone := c.cfg.CachePool + "/" + name

	if _, err := c.rbdCmd(ctx, false, noBlocklist("rename", disk, clone)...); err != nil &&
		!isNoSuchFile(err) {
		return fmt.Errorf("ceph: rename the unpublished golden %s back to %s as client.%s: %w",
			disk, clone, c.cfg.User, err)
	}

	return c.removeSnapshot(ctx, clone+"@"+generation)
}

// CloneGolden clones a golden's generation into the cache pool, maps it, and
// returns the host device, as CloneRoot does for an image-pool generation.
//
// NEVER GROWN: a restored guest's kernel has the filesystem mounted at the size it
// had at capture.
func (c *Client) CloneGolden(ctx context.Context, ref, name string) (string, error) {
	if _, _, err := splitGolden(ref); err != nil {
		return "", err
	}

	if err := checkCloneName(name); err != nil {
		return "", err
	}

	src := c.cfg.CachePool + "/" + ref
	dst := c.cfg.CachePool + "/" + name

	if _, err := c.rbdCmd(ctx, false, "clone", src, dst); err != nil {
		if isNoSuchFile(err) {
			return "", fmt.Errorf("%w: %s could not be cloned as client.%s: %w",
				ErrNoSuchGolden, src, c.cfg.User, err)
		}

		return "", fmt.Errorf("ceph: clone %s to %s as client.%s: %w", src, dst, c.cfg.User, err)
	}

	device, err := c.mapRoot(ctx, name)
	if err != nil {
		// AS CloneRoot's map failure: whatever this host maps of it is unmapped first,
		// on a context of its own, and a clone that cannot be unmapped stays for the
		// launch's own unwind.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), MapTimeout)
		defer cancel()

		if unmapErr := c.unmapAll(cleanupCtx, name); unmapErr != nil {
			return "", fmt.Errorf("%w (and the clone it made is still mapped here, so %s stays in the "+
				"pool for the launch's cleanup: %w)", err, dst, unmapErr)
		}

		if rmErr := c.removeClone(cleanupCtx, name); rmErr != nil {
			return "", fmt.Errorf("%w (and the clone it made could not be removed, so %s is "+
				"holding pool space: %w)", err, dst, rmErr)
		}

		return "", err
	}

	return device, nil
}

// removeSnapshot removes one snapshot, an absent one being success.
func (c *Client) removeSnapshot(ctx context.Context, spec string) error {
	if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "rm", spec)...); err != nil &&
		!isNoSuchFile(err) {
		return fmt.Errorf("ceph: remove the snapshot %s as client.%s: %w", spec, c.cfg.User, err)
	}

	return nil
}

// Golden is one golden the cache pool holds, keyed by the builder's lease id that
// names its images.
type Golden struct {
	// Builder is the lease id: the golden's disk is GoldenPrefix+Builder.
	Builder string
	// Disk reports whether the system disk is there; a golden whose disk is gone
	// and whose shared files are not is a reclaim that stopped partway.
	Disk bool
	// Meta is what the disk's metadata says published it, by key (goldenMetaKeys).
	Meta map[string]string
	// Generations are the disk's live generations, and Children the clones that read
	// any of them, the snapshot trash's included (measured, 2026-11-30: `rbd children`
	// of the image lists a clone of a generation already removed to the trash).
	Generations []string
	Children    []string
	// Shared reports whether both of its shared files are in the pool, and Files
	// whether any of them is: a golden with no disk and no files is gone, and one with
	// files and no disk is a reclaim or a share that stopped partway.
	Shared bool
	Files  bool
	// Read reports that everything this entry describes was read. False, its zero
	// value, is could-not-tell: a disk, or with no disk a shared file, the pool lists
	// but rbd cannot open (an interrupted move the purge finishes, or a removal cut
	// short), whose empty fields mean nothing.
	Read bool
}

// errGoldenUnopenable is a golden's disk the pool lists but rbd cannot open.
var errGoldenUnopenable = errors.New("is listed in the pool but cannot be opened (an interrupted move the " +
	"purge finishes, or a removal cut short)")

// goldenSuffixes are the names beside a golden's disk: its shared files.
const (
	goldenStateSuffix  = "-state"
	goldenMemorySuffix = "-memory"
)

// goldenBuilderOf reads golden-<lease id>[-state|-memory], answering the lease id
// and the suffix, or false for any other name.
func goldenBuilderOf(name string) (string, string, bool) {
	rest, ok := strings.CutPrefix(name, GoldenPrefix)
	if !ok {
		return "", "", false
	}

	builder, suffix := rest, ""

	for _, s := range []string{goldenStateSuffix, goldenMemorySuffix} {
		if b, found := strings.CutSuffix(rest, s); found {
			builder, suffix = b, s
		}
	}

	if !isLeaseID(builder) {
		return "", "", false
	}

	return builder, suffix, true
}

// isLeaseID reports whether s has the shape alloc mints: 32 lowercase hex characters.
func isLeaseID(s string) bool {
	if len(s) != 32 {
		return false
	}

	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}

	return true
}

// ListGoldens lists every golden the cache pool holds, in name order, with what each
// says published it, its generations and the clones that read them.
//
// IT ERRORS RATHER THAN ANSWERING SHORT: a reclaim sweep reads it, and a golden left
// out of an answer is one nobody is told about. A golden whose disk vanishes between
// the listing and its reading is left out, because it is no longer there to report.
func (c *Client) ListGoldens(ctx context.Context) ([]Golden, error) {
	names, err := c.cacheImages(ctx)
	if err != nil {
		return nil, err
	}

	found := map[string]*Golden{}

	var order []string

	for _, name := range names {
		builder, suffix, ok := goldenBuilderOf(name)
		if !ok {
			continue
		}

		g, seen := found[builder]
		if !seen {
			g = &Golden{Builder: builder}
			found[builder] = g
			order = append(order, builder)
		}

		if suffix == "" {
			g.Disk = true
		} else {
			g.Files = true
		}
	}

	goldens := make([]Golden, 0, len(order))

	for _, builder := range order {
		g := found[builder]
		unreadable := false
		g.Shared = slices.Contains(names, GoldenPrefix+builder+goldenStateSuffix) &&
			slices.Contains(names, GoldenPrefix+builder+goldenMemorySuffix)

		if g.Disk {
			gone, err := c.readGolden(ctx, g)

			// ONE GOLDEN THAT WILL NOT OPEN IS REPORTED AS SUCH, not every golden's
			// listing failed for it: a sweep still sees the rest, and a reclaim of it
			// refuses on its own.
			if errors.Is(err, errGoldenUnopenable) {
				unreadable, g.Meta, g.Generations, g.Children, err = true, nil, nil, nil, nil
			}

			if err != nil {
				return nil, err
			}

			if gone {
				g.Disk = false
			}
		}

		// NO DISK TO SAY WHO PUBLISHED IT, so its files say, when they agree.
		if !g.Disk && g.Files {
			deployment, err := c.sharedDeployment(ctx, g.Builder, names)
			if errors.Is(err, errGoldenUnopenable) {
				unreadable, err = true, nil
			}

			if err != nil {
				return nil, err
			}

			if !unreadable {
				g.Meta = map[string]string{}
				if deployment != "" {
					g.Meta["deployment"] = deployment
				}
			}
		}

		g.Read = !unreadable
		goldens = append(goldens, *g)
	}

	return goldens, nil
}

// sharedDeployment is the deployment a golden's remaining shared files record, ""
// when none records one, and an error when two record different ones or one cannot
// be read.
func (c *Client) sharedDeployment(ctx context.Context, builder string, names []string) (string, error) {
	var deployment string

	for _, suffix := range []string{goldenStateSuffix, goldenMemorySuffix} {
		// ONLY WHAT THE POOL LISTED, which names: one listed that rbd will not open is
		// unreadable, never gone.
		if !slices.Contains(names, GoldenPrefix+builder+suffix) {
			continue
		}

		image := c.cfg.CachePool + "/" + GoldenPrefix + builder + suffix

		meta, err := c.rawMeta(ctx, image)
		if errors.Is(err, ErrNoSuchGolden) {
			return "", fmt.Errorf("ceph: %s %w", image, errGoldenUnopenable)
		}

		if err != nil {
			return "", err
		}

		owner := meta[goldenMetaPrefix+"deployment"]

		switch {
		case owner == "" || owner == deployment:
		case deployment == "":
			deployment = owner
		default:
			return "", fmt.Errorf("ceph: the shared files of %s%s record deployments %s and %s", GoldenPrefix,
				builder, bounded(deployment), bounded(owner))
		}
	}

	return deployment, nil
}

// readGolden fills in a golden's metadata, generations and children, answering
// whether its disk turned out not to be there.
func (c *Client) readGolden(ctx context.Context, g *Golden) (bool, error) {
	disk := c.cfg.CachePool + "/" + GoldenPrefix + g.Builder

	meta, err := c.goldenMeta(ctx, disk)
	if err != nil {
		if errors.Is(err, ErrNoSuchGolden) {
			return c.goldenGone(ctx, disk)
		}

		return false, err
	}

	g.Meta = meta

	out, err := c.rbdCmd(ctx, true, "snap", "ls", disk)
	if err != nil {
		if isNoSuchFile(err) {
			return c.goldenGone(ctx, disk)
		}

		return false, fmt.Errorf("ceph: list the generations of %s: %w", disk, err)
	}

	var snaps []snapshot
	if err := json.Unmarshal(trimSpace(out), &snaps); err != nil || snaps == nil {
		return false, fmt.Errorf("ceph: %s did not answer with a json snapshot list for %s", c.bin, disk)
	}

	for _, snap := range snaps {
		g.Generations = append(g.Generations, snap.Name)
	}

	children, err := c.goldenChildren(ctx, disk)
	if err != nil {
		if errors.Is(err, ErrNoSuchGolden) {
			return c.goldenGone(ctx, disk)
		}

		return false, err
	}

	g.Children = children

	return false, nil
}

// goldenMeta reads the metadata a golden's disk carries about who published it.
func (c *Client) goldenMeta(ctx context.Context, disk string) (map[string]string, error) {
	out, err := c.rbdCmd(ctx, true, "image-meta", "list", disk)
	if err != nil {
		if isNoSuchFile(err) {
			return nil, fmt.Errorf("%w: %s", ErrNoSuchGolden, disk)
		}

		return nil, fmt.Errorf("ceph: read who published %s: %w", disk, err)
	}

	// NOTHING AT ALL IS AN IMAGE WITH NO METADATA (measured, 2026-11-30): rbd prints
	// no json object for one.
	all := map[string]string{}
	if len(trimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &all); err != nil || all == nil {
			return nil, fmt.Errorf("ceph: %s did not answer with the metadata of %s as a json object",
				c.bin, disk)
		}
	}

	meta := map[string]string{}

	for _, key := range goldenMetaKeys {
		if value, ok := all[goldenMetaPrefix+key]; ok {
			meta[key] = value
		}
	}

	return meta, nil
}

// goldenChildren lists the clones that read any generation of a golden's disk.
func (c *Client) goldenChildren(ctx context.Context, disk string) ([]string, error) {
	out, err := c.rbdCmd(ctx, true, "children", disk)
	if err != nil {
		if isNoSuchFile(err) {
			return nil, fmt.Errorf("%w: %s", ErrNoSuchGolden, disk)
		}

		return nil, fmt.Errorf("ceph: list the clones of %s: %w", disk, err)
	}

	var children []struct {
		Pool  string `json:"pool"`
		Image string `json:"image"`
	}

	// NOTHING PRINTED IS NO CLONES; json null is no answer, never "none".
	if len(trimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &children); err != nil || children == nil {
			return nil, fmt.Errorf("ceph: %s did not answer with a json list of the clones of %s", c.bin, disk)
		}
	}

	names := make([]string, 0, len(children))
	for _, child := range children {
		names = append(names, child.Pool+"/"+child.Image)
	}

	slices.Sort(names)

	return names, nil
}

// ReclaimGolden removes a golden from the cache pool: its shared files, then every
// generation of its disk, then the disk itself to the trash.
//
// THE CALLER HOLDS THE PERMISSION: the ledger's proof that nothing names this golden
// and nothing will restore it. A node judging from what it sees would be proving
// abandonment from absence.
//
// ONLY A GOLDEN deployment PUBLISHED. Several deployments can share a cache pool and
// a caller's ledger knows only its own goldens, so the disk's recorded deployment must
// be deployment: a disk recording another, recording none, or whose metadata cannot be
// read is refused, and left for an operator.
//
// A FORK STILL RUNNING KEEPS RUNNING. Measured on the reference node (2026-11-30, Ceph
// 20.2.0): `snap rm` of a generation a clone reads moves it to the snapshot trash and
// the clone goes on reading it; `rbd rm` of the disk is then refused (exit 39, "image
// has snapshots with linked clones"), so the disk goes to the trash with `trash mv`,
// which succeeds; `trash rm` of it is refused (exit 39) while the clone lives and
// succeeds once it is gone, which the trash purge does (PurgeTrash). The trashed
// snapshot leaves by itself once its last clone does.
//
// UNDER THE SHARE LOCK, so no share puts back what it removes; and the golden's name
// is retired (GoldenNameFree) before anything is removed, so a purge finishing an
// interrupted move by that name can never take a golden published since. It refuses
// with ErrGoldenOpen while anything watches the disk or the builder's root disk is
// in the pool, and an ENOENT is gone only as the pool's listing says (goldenGone).
//
// IDEMPOTENT: each step finds what an earlier, interrupted reclaim left. A disk
// already gone leaves only the shared files to remove.
func (c *Client) ReclaimGolden(ctx context.Context, builder, deployment string) error {
	if !isLeaseID(builder) {
		return fmt.Errorf("ceph: %s does not name a golden's builder", bounded(builder))
	}

	if strings.TrimSpace(deployment) == "" {
		return errors.New("ceph: a reclaim must name the deployment whose golden it removes")
	}

	// UNDER THE SHARE LOCK, so no share puts back the files this removes and leaves them
	// unlabelled beside a disk that is gone, where nothing could prove them ours.
	return c.withShareLock(ctx, func() error { return c.reclaimLocked(ctx, builder, deployment) })
}

// reclaimLocked is ReclaimGolden under the share lock.
func (c *Client) reclaimLocked(ctx context.Context, builder, deployment string) error {
	disk := c.cfg.CachePool + "/" + GoldenPrefix + builder

	meta, err := c.goldenMeta(ctx, disk)

	switch {
	case errors.Is(err, ErrNoSuchGolden):
		// THE DISK IS ALREADY GONE, as the pool's listing proves, which a reclaim leaves
		// only after the shared files: what remains of them was shared without its disk,
		// and is removed only if it names the deployment itself.
		if gone, err := c.goldenGone(ctx, disk); !gone {
			return err
		}

		return c.removeSharedGolden(ctx, builder, deployment, false)
	case err != nil:
		return fmt.Errorf("ceph: reclaim %s: %w", disk, err)
	case meta["deployment"] == "":
		return fmt.Errorf("ceph: %s records no deployment, so it is left for an operator rather than "+
			"reclaimed by %s", disk, bounded(deployment))
	case meta["deployment"] != deployment:
		return fmt.Errorf("ceph: %s was published by deployment %s, not %s, and is not reclaimed", disk,
			bounded(meta["deployment"]), bounded(deployment))
	}

	// NOT WHILE ANYTHING HAS IT OPEN, which is its builder, still mapping the disk it
	// booted: a golden whose build runs could be published again under its name, which
	// the purge's finishing of an interrupted move relies on never happening. Its
	// forks open no watch on it (a mapped clone's parent has no watchers, measured on
	// ubuntu-01 with Ceph 20.2.0, 2026-11-30), so they never stop a reclaim.
	if err := c.goldenUnwatched(ctx, disk); err != nil {
		return err
	}

	// THE NAME RETIRED FOR GOOD BEFORE ANYTHING IS REMOVED, AND THE BUILDER LOOKED FOR
	// AFTER: an interrupted move is finished by the purge by this name, on any node and
	// however late (resumeTrashMove), so no golden may be published under it again
	// (GoldenNameFree). A capture that read the name free before it was retired still
	// has its builder's root disk in the pool, which the look after finds, until it
	// renames that disk onto the golden's name, which Ceph refuses while this disk holds
	// it: so no publication lands under a retired name, with no lock between the two.
	if _, err := c.rbdCmd(ctx, false, "image-meta", "set", c.cfg.CachePool+"/"+goldenShareLockName,
		reclaimedKey(builder), deployment); err != nil {
		return fmt.Errorf("ceph: retire the name of %s as client.%s: %w", disk, c.cfg.User, err)
	}

	if err := c.goldenBuilderAbsent(ctx, builder); err != nil {
		return err
	}

	// THE SHARED FILES FIRST, while the labelled disk still proves the golden this
	// deployment's: a share interrupted before its labels left an image that records
	// nothing, and once the disk is gone nothing could prove it ours again.
	if err := c.removeSharedGolden(ctx, builder, deployment, true); err != nil {
		return err
	}

	out, err := c.rbdCmd(ctx, true, "snap", "ls", disk)
	if err != nil && !isNoSuchFile(err) {
		return fmt.Errorf("ceph: list the generations of %s: %w", disk, err)
	}

	if err == nil {
		var snaps []snapshot
		if err := json.Unmarshal(trimSpace(out), &snaps); err != nil || snaps == nil {
			return fmt.Errorf("ceph: %s did not answer with a json snapshot list for %s", c.bin, disk)
		}

		for _, snap := range snaps {
			if err := c.removeSnapshot(ctx, disk+"@"+snap.Name); err != nil {
				return err
			}
		}
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("trash", "mv", disk)...); err != nil {
		if !isNoSuchFile(err) {
			return fmt.Errorf("ceph: move %s to the trash as client.%s: %w", disk, c.cfg.User, err)
		}

		// ENOENT IS GONE ONLY AS THE LISTING SAYS.
		if gone, err := c.goldenGone(ctx, disk); !gone {
			return err
		}
	}

	return nil
}

// goldenGone confirms an image rbd answered ENOENT for is gone, from the pool's
// listing: rbd answers ENOENT alike for an image it cannot open and for none
// (imageExists), and one still listed is refused as could-not-tell, as is a listing
// that cannot be read.
func (c *Client) goldenGone(ctx context.Context, disk string) (bool, error) {
	listed, err := c.imageExists(ctx, disk)

	switch {
	case err != nil:
		return false, fmt.Errorf("ceph: could not tell whether %s is gone: %w", disk, err)
	case listed:
		return false, fmt.Errorf("ceph: %s %w, so it is not taken for gone", disk, errGoldenUnopenable)
	default:
		return true, nil
	}
}

// reclaimedKey is the share-lock image's metadata key that retires builder's golden
// name once a reclaim has begun.
func reclaimedKey(builder string) string { return "billet.reclaimed." + builder }

// goldenUnwatched answers nil only when rbd names no watcher of disk; one watched is
// ErrGoldenOpen, naming who has it, and one whose watchers it cannot name is refused
// as could-not-tell.
func (c *Client) goldenUnwatched(ctx context.Context, disk string) error {
	out, err := c.rbdCmd(ctx, true, "status", disk)
	if err != nil {
		return fmt.Errorf("ceph: could not tell whether anything has %s open, so it is not reclaimed: %w", disk,
			err)
	}

	type watcher struct {
		Address string `json:"address"`
		Client  int64  `json:"client"`
	}

	var status struct {
		Watchers *[]watcher `json:"watchers"`
	}
	if err := json.Unmarshal(out, &status); err != nil || status.Watchers == nil {
		return fmt.Errorf("ceph: %s did not name the watchers of %s, so it is not reclaimed", c.bin, disk)
	}

	if len(*status.Watchers) == 0 {
		return nil
	}

	// THE CLUSTER'S OWN RECORD OF WHO HAS IT, so an operator can find a mapping a
	// teardown left behind (`rbd device list` on that host).
	holders := make([]string, 0, len(*status.Watchers))
	for _, w := range *status.Watchers {
		holders = append(holders, fmt.Sprintf("client.%d at %s", w.Client, bounded(w.Address)))
	}

	return fmt.Errorf("ceph: %w: %s is mapped by %s (its builder, or a mapping a teardown left), so it is not "+
		"reclaimed", ErrGoldenOpen, disk, strings.Join(holders, ", "))
}

// GoldenNameFree answers nil only when no reclaim has retired golden's name, as two
// records say: the share-lock image's retirement key, and the cache
// pool's trash, where a reclaimed golden of that name stays until the purge deletes
// it. A reclaim retires the name before it removes anything, and the purge may finish
// an interrupted move by that name on any node and however late (resumeTrashMove), so
// a golden published under it again could be the image moved: a retired name is never
// published again, and its build is captured under a new lease. Any answer that
// cannot tell refuses.
//
// BOTH, because either can be lost alone: an operator removing the lock image takes
// every key with it, and the trash forgets a golden once the purge deletes it. What
// neither holds is a lost lock image AND a purger that stalled between its proof and
// its move past another purger's deletion of the entry and a relaunched builder's
// boot, hold and capture.
//
// A KEY IS MISSING ONLY FROM AN IMAGE THAT OPENS, never as an ENOENT from a get alone,
// which rbd answers alike for a missing key and an image it cannot open: one still
// listed that will not open is could-not-tell.
func (c *Client) GoldenNameFree(ctx context.Context, golden string) error {
	builder, _, ok := goldenBuilderOf(golden)
	if !ok || !isLeaseID(builder) {
		return fmt.Errorf("ceph: %s does not name a golden's disk", bounded(golden))
	}

	retired := fmt.Errorf("ceph: %w: the golden of lease %s was reclaimed, so %s is never published again; "+
		"capture the build under a new lease", ErrGoldenRetired, builder, golden)
	unknown := func(err error) error {
		return fmt.Errorf("ceph: could not tell whether %s was reclaimed, so it is not published: %w", golden, err)
	}

	out, err := c.rbdCmd(ctx, true, "trash", "list", c.cfg.CachePool)
	if err != nil {
		return unknown(err)
	}

	var entries []cacheTrashImage
	if err := json.Unmarshal(out, &entries); err != nil || entries == nil {
		return unknown(fmt.Errorf("%s did not answer with a json trash list", c.bin))
	}

	for _, entry := range entries {
		if entry.Name == golden {
			return retired
		}
	}

	lockImage := c.cfg.CachePool + "/" + goldenShareLockName

	// ONE KEY, NEVER THE IMAGE'S WHOLE METADATA AS JSON: rbd does not escape keys, and
	// the heartbeat keys beside the retirements carry a host's name (measured facts,
	// 2026-11-04), so one odd name would refuse every capture.
	_, err = c.rbdCmd(ctx, false, "image-meta", "get", lockImage, reclaimedKey(builder))

	switch {
	case err == nil:
		return retired
	case !isNoSuchFile(err):
		return unknown(err)
	}

	// ENOENT FOR A MISSING KEY OR AN IMAGE THAT WILL NOT OPEN: `rbd info` opens it, and
	// one that opens lacks the key.
	_, err = c.rbdCmd(ctx, true, "info", lockImage)

	switch {
	case err == nil:
		return nil
	case !isNoSuchFile(err):
		return unknown(err)
	}

	listed, err := c.imageExists(ctx, lockImage)

	switch {
	case err != nil:
		return unknown(err)
	case listed:
		return unknown(fmt.Errorf("%s %w", lockImage, errGoldenUnopenable))
	default:
		return nil
	}
}

// goldenBuilderAbsent answers nil only when the cache pool has no root disk for the
// golden's builder: one there is a build launched again under its lease, which could
// publish a golden of the same name, and is ErrGoldenOpen; an answer that cannot tell
// is refused.
func (c *Client) goldenBuilderAbsent(ctx context.Context, builder string) error {
	root := c.cfg.CachePool + "/billet-" + builder

	// THE POOL'S LISTING, NOT AN OPEN: rbd answers ENOENT alike for an image it cannot
	// open and for none (imageExists), and one that cannot open is still there.
	exists, err := c.imageExists(ctx, root)

	switch {
	case err != nil:
		return fmt.Errorf("ceph: could not tell whether the builder's root disk %s is in the pool: %w", root, err)
	case exists:
		return fmt.Errorf("ceph: %w: the builder's root disk %s is in the pool, so its build may publish "+
			"again under the golden's name", ErrGoldenOpen, root)
	default:
		return nil
	}
}

// goldenTrashName reports whether a trash entry is a golden's disk a reclaim moved
// there: GoldenPrefix and a lease id, never a shared file, which is removed, not
// trashed.
func goldenTrashName(name string) bool {
	_, suffix, ok := goldenBuilderOf(name)

	return ok && suffix == ""
}

// StoreID names the store a golden's disk and files are kept in: this cluster's fsid
// and the cache pool. Goldens are shared, fetched and reclaimed only between nodes
// whose store is the same, because on AWS metal each host runs a Ceph of its own
// (ADR-030) and a golden captured there can never be read elsewhere.
func (c *Client) StoreID(ctx context.Context) (string, error) {
	out, err := c.cephCmd(ctx, false, "fsid")
	if err != nil {
		return "", fmt.Errorf("ceph: read the cluster's fsid as client.%s: %w", c.cfg.User, err)
	}

	fsid := strings.TrimSpace(string(out))
	if !isFSID(fsid) {
		return "", fmt.Errorf("ceph: %s answered %s for the cluster's fsid, which is not one", c.ceph,
			bounded(fsid))
	}

	return "ceph:" + fsid + "/" + c.cfg.CachePool, nil
}

// RootStoreID names the store a root disk's clone is made in, StoreID's answer, asked of the
// cluster at every launch (#1285): a jail records it beside its clone, so a node configured
// since with another cluster or pool never discards a clone there in its stead.
func (c *Client) RootStoreID(ctx context.Context) (string, error) {
	return c.StoreID(ctx)
}

// RootStoreHolds answers nil when the store a teardown of name acts on is recorded, the one
// it was made in: the cluster is asked now, not the answer a launch was given, since a
// configuration replaced under a running process sends every command to the cluster it names.
func (c *Client) RootStoreHolds(ctx context.Context, name, recorded string) error {
	now, err := c.StoreID(ctx)
	if err != nil {
		return err
	}

	if now != recorded {
		return fmt.Errorf("ceph: %s was made in %s, and this node's store is %s", name, recorded, now)
	}

	return nil
}

// isFSID reports whether s has a cluster fsid's shape: a lowercase UUID.
func isFSID(s string) bool {
	if len(s) != 36 {
		return false
	}

	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
				return false
			}
		}
	}

	return true
}

// checkGoldenName refuses a golden name that is not GoldenPrefix and a lease id: the
// one name ListGoldens and ReclaimGolden know, so a golden published under any other
// could never be listed or reclaimed.
func checkGoldenName(golden string) error {
	if err := checkCloneName(golden); err != nil {
		return err
	}

	if _, suffix, ok := goldenBuilderOf(golden); !ok || suffix != "" {
		return fmt.Errorf("ceph: %s is not a golden's system disk: its name is %s and a builder's "+
			"lease id", bounded(golden), GoldenPrefix)
	}

	return nil
}

// splitGolden reads golden@generation, refusing anything else.
func splitGolden(ref string) (string, string, error) {
	golden, generation, found := strings.Cut(ref, "@")
	if !found || !snapshotSpec.MatchString(ref) {
		return "", "", fmt.Errorf("ceph: %s is not a golden's generation, written golden@generation",
			bounded(ref))
	}

	if err := checkGoldenName(golden); err != nil {
		return "", "", err
	}

	if _, ok := ParseGeneration(generation); !ok {
		return "", "", fmt.Errorf("ceph: %s does not name a generation billet published", bounded(ref))
	}

	return golden, generation, nil
}

// TrashedGoldenClones lists the clones still reading builder's golden from the cache
// pool's trash, where a reclaim moved it and the purge keeps it until its last clone
// is gone; none when the trash holds no such golden. Asked by the trash entry's id:
// `rbd children --image-id` of a trashed image lists the clones of its generations,
// in the snapshot trash too (measured on ubuntu-01, Ceph 20.2.0, 2026-11-30).
func (c *Client) TrashedGoldenClones(ctx context.Context, builder string) ([]string, error) {
	if !isLeaseID(builder) {
		return nil, fmt.Errorf("ceph: %s does not name a golden's builder", bounded(builder))
	}

	out, err := c.rbdCmd(ctx, true, "trash", "list", c.cfg.CachePool)
	if err != nil {
		return nil, fmt.Errorf("ceph: read the cache pool's trash: %w", err)
	}

	var entries []cacheTrashImage
	if err := json.Unmarshal(out, &entries); err != nil || entries == nil {
		return nil, fmt.Errorf("ceph: %s did not answer with a json trash list", c.bin)
	}

	var clones []string

	for _, entry := range entries {
		if entry.Name != GoldenPrefix+builder {
			continue
		}

		if entry.ID == "" || strings.ContainsAny(entry.ID, "/@ ") || strings.HasPrefix(entry.ID, "-") {
			return nil, fmt.Errorf("ceph: the trash holds %s under an unusable identity", entry.Name)
		}

		out, err := c.rbdCmd(ctx, true, "children", "-p", c.cfg.CachePool, "--image-id", entry.ID)
		if err != nil {
			return nil, fmt.Errorf("ceph: list the clones of the reclaimed %s: %w", entry.Name, err)
		}

		var children []struct {
			Pool  string `json:"pool"`
			Image string `json:"image"`
		}

		if len(trimSpace(out)) > 0 {
			if err := json.Unmarshal(out, &children); err != nil {
				return nil, fmt.Errorf("ceph: %s did not answer with a json list of the clones of %s", c.bin,
					entry.Name)
			}
		}

		for _, child := range children {
			clones = append(clones, child.Pool+"/"+child.Image)
		}
	}

	slices.Sort(clones)

	return clones, nil
}

// GenerationLockName is the image-pool image whose advisory lock a reap holds while it
// removes generations and a publication holds from proving its clone's generation live
// to renaming the clone a golden. IN THE IMAGE POOL, where the generations are, so
// every deployment sharing it takes the same lock whatever its cache pool; and not the
// publish lock (LockImageName), which an image pull holds for minutes while a
// capture's guest would wait paused. A dot name, never a guest image (Images). It
// stays for good, as the publish lock's image does.
const GenerationLockName = ".golden-generation-lock"

// generationLock is the generation lock's spec.
func (c *Client) generationLock() string { return c.cfg.ImagePool + "/" + GenerationLockName }

// generationLockStaleAfter is how old a generation lock must be before a silent one is
// broken: a publication holds it for a few rbd calls and a reap for one generation's
// removal, each beating every HeartbeatInterval, and a break also waits out
// HeartbeatObservation of silence; so a holder that died costs a paused capture about
// two and a half minutes, which its own two-minute wait mostly outlasts.
const generationLockStaleAfter = time.Minute

// generationLockWait bounds how long a publication, whose guest is paused, waits for
// the generation lock.
const generationLockWait = 2 * time.Minute

// generationLockRetry is how often a publication asks for the generation lock again,
// never doubling, and generationLockYield how long a reap leaves it free between two
// generations: several of a publication's asks fall in each gap, so a reap of many
// generations never keeps a paused capture waiting past one removal.
const (
	generationLockRetry = 250 * time.Millisecond
	generationLockYield = time.Second
)

// generationWaitKey is the generation lock image's metadata key a publication writes a
// fresh token to before every attempt at the lock, and removes once it holds it or has
// given up: a reap defers to it between generations (deferToPublications), so a
// capture waiting with its guest paused is handed the lock rather than left to win a
// race against the reap's next attempt.
const generationWaitKey = "billet.waiting"

// generationWaitObservation is how long a reap watches the waiting token between two
// reads, and waitingTokenStaleAfter how long it must stay unchanged before the reap
// clears it: past HeartbeatObservation, since a publication inside one attempt at a
// lock whose holder died writes no token for that long.
//
// THE STALE BOUND IS A PUBLICATION'S WHOLE WAIT: none waits for the lock longer than
// generationLockWait, so a token unchanged that long is no waiting publication's,
// whatever one attempt of it took.
const (
	generationWaitObservation = 5 * time.Second
	waitingTokenStaleAfter    = generationLockWait
)

// announceWaiting writes a fresh token to generationWaitKey: a publication still
// wants the generation lock. Best effort: a token that is not written only leaves the
// reap free to take its turn.
func (c *Client) announceWaiting(ctx context.Context) {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return
	}

	//nolint:errcheck // best effort, as the doc says
	_, _ = c.rbdCmd(ctx, false, "image-meta", "set", c.generationLock(), generationWaitKey,
		hex.EncodeToString(nonce[:]))
}

// withdrawWaiting removes the waiting token, on a context of its own. Best effort: one
// left behind stops changing, and the reap clears it after one observation.
func (c *Client) withdrawWaiting(ctx context.Context) {
	removeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.wait)
	defer cancel()

	//nolint:errcheck // best effort, as the doc says
	_, _ = c.rbdCmd(removeCtx, false, "image-meta", "remove", c.generationLock(), generationWaitKey)
}

// deferToPublications waits while a publication keeps renewing its waiting token, a
// little past waitingTokenStaleAfter at most, and clears a token unchanged that long:
// one a publication that died or gave up left. Tokens are compared, never times, so no
// two nodes' clocks are. A token that cannot be read is an error, and the reap goes no
// further.
func (c *Client) deferToPublications(ctx context.Context) error {
	waited, unchanged := time.Duration(0), time.Duration(0)

	last, waiting, err := c.waitingToken(ctx)

	for err == nil && waiting && waited < waitingTokenStaleAfter+2*generationWaitObservation {
		if err := c.observeWaiting(ctx); err != nil {
			return err
		}

		waited += generationWaitObservation

		var token string

		token, waiting, err = c.waitingToken(ctx)
		if err != nil || !waiting {
			break
		}

		if token != last {
			last, unchanged = token, 0

			continue
		}

		unchanged += generationWaitObservation
		if unchanged >= waitingTokenStaleAfter {
			c.withdrawWaiting(ctx)

			return nil
		}
	}

	return err
}

// waitingToken reads generationWaitKey, answering whether one is there.
func (c *Client) waitingToken(ctx context.Context) (string, bool, error) {
	out, err := c.rbdCmd(ctx, false, "image-meta", "get", c.generationLock(), generationWaitKey)

	switch {
	case err == nil:
		return strings.TrimSpace(string(out)), true, nil
	case isNoSuchFile(err):
		return "", false, nil
	default:
		return "", false, fmt.Errorf("ceph: tell whether a publication waits for the generation lock: %w", err)
	}
}

// observeWaiting waits generationWaitObservation, or until ctx ends; a test replaces it.
func (c *Client) observeWaiting(ctx context.Context) error {
	if c.waitObserve != nil {
		return c.waitObserve(ctx)
	}

	wait := time.NewTimer(generationWaitObservation)
	defer wait.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("ceph: reap: %w", ctx.Err())
	case <-wait.C:
		return nil
	}
}

// GoldenSourceLive answers nil only when the builder's root disk name is still a
// clone of a live generation: what PublishRoot proves again under the generation
// lock, asked before a capture pauses its guest.
func (c *Client) GoldenSourceLive(ctx context.Context, name string) error {
	if err := checkCloneName(name); err != nil {
		return err
	}

	return c.sourceGenerationLive(ctx, c.cfg.CachePool+"/"+name)
}

// sourceGenerationLive answers nil only when clone's parent generation is still one
// of its image's live snapshots: a reap removes it with `snap rm`, after which it
// lives on only in the snapshot trash for clones already made, with its kernel
// pairing gone. Anything that cannot tell is refused.
func (c *Client) sourceGenerationLive(ctx context.Context, clone string) error {
	out, err := c.rbdCmd(ctx, true, "info", clone)
	if err != nil {
		return fmt.Errorf("ceph: could not tell which generation %s was cloned from: %w", clone, err)
	}

	var info struct {
		Parent *struct {
			Pool     string `json:"pool"`
			Image    string `json:"image"`
			Snapshot string `json:"snapshot"`
		} `json:"parent"`
	}
	if err := json.Unmarshal(out, &info); err != nil || info.Parent == nil || info.Parent.Image == "" ||
		info.Parent.Snapshot == "" {
		return fmt.Errorf("ceph: %s did not name the generation %s was cloned from", c.bin, clone)
	}

	source := info.Parent.Pool + "/" + info.Parent.Image

	snaps, err := c.rbdCmd(ctx, true, "snap", "ls", source)
	if err != nil {
		return fmt.Errorf("ceph: could not tell whether %s@%s is still a generation: %w", source,
			info.Parent.Snapshot, err)
	}

	var live []snapshot
	if err := json.Unmarshal(trimSpace(snaps), &live); err != nil || live == nil {
		return fmt.Errorf("ceph: %s did not answer with a json snapshot list for %s", c.bin, source)
	}

	if !slices.ContainsFunc(live, func(s snapshot) bool { return s.Name == info.Parent.Snapshot }) {
		return fmt.Errorf("ceph: the generation %s@%s that %s was cloned from was reaped, so it is not published "+
			"as a golden; launch the build again", source, info.Parent.Snapshot, clone)
	}

	return nil
}

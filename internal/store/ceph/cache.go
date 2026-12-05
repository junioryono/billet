package ceph

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	storecontract "github.com/junioryono/billet/internal/store"
)

const (
	cacheIndexName = ".cache-index"
	// CacheLockStaleAfter bounds recovery from a cache-index holder that dies.
	// Ten minutes spans twenty heartbeat intervals and is far past the ordinary
	// metadata critical sections. A holder older than this is still never broken
	// while its heartbeat moves, including a longer eviction pass.
	CacheLockStaleAfter  = 10 * time.Minute
	cacheLockRetryDelay  = 250 * time.Millisecond
	cacheLockRecoveryGap = 30 * time.Second
	cacheLockWaitLimit   = CacheLockStaleAfter + HeartbeatObservation + cacheLockRecoveryGap
	cacheVolumeTTL       = 7 * time.Hour
	cacheMetaPrefix      = "billet.cache."
	maxCacheCloneDepth   = 8
	cacheCompactionLimit = 10 * time.Minute
	// partialCompactionLimit bounds removing what a compaction cut short left. A
	// flatten killed at its bound leaves its client's watcher and lock on the image
	// for about half a minute, during which `rbd rm` waits: one took 28.6 s, and one
	// killed at the ordinary 15 s left a watcher of its own for the next to wait on
	// (Ceph 20.2.0, 2026-11-04). No longer, since it runs in a request a guest is
	// waiting on: past this the image is left for eviction, and that is said.
	partialCompactionLimit = 45 * time.Second
)

var (
	_ storecontract.Store           = (*Client)(nil)
	_ storecontract.DeviceProver    = (*Client)(nil)
	_ storecontract.NamedCandidates = (*Client)(nil)
)

type filesystemVerifier func(context.Context, string) (storecontract.Filesystem, error)

func withFilesystemVerifier(verify filesystemVerifier) Option {
	return func(c *Client) {
		if verify != nil {
			c.verify = verify
		}
	}
}

type cachePointer struct {
	Key            string                     `json:"key,omitempty"`
	Generation     string                     `json:"generation"`
	Handle         string                     `json:"handle"`
	UsedAt         time.Time                  `json:"used_at"`
	PublishedAt    time.Time                  `json:"published_at,omitempty"`
	RetentionHours int                        `json:"retention_hours,omitempty"`
	WriterID       string                     `json:"writer_id,omitempty"`
	Fence          storecontract.FencingToken `json:"fence,omitempty"`
	Previous       string                     `json:"previous,omitempty"`
}

// Match finds the exact key or the newest pointer under the first restore prefix.
func (c *Client) Match(
	ctx context.Context,
	exact string,
	restorePrefixes []string,
) (string, string, error) {
	if err := checkCacheKey(exact); err != nil {
		return "", "", err
	}
	for _, prefix := range restorePrefixes {
		if err := checkCacheKey(prefix); err != nil {
			return "", "", err
		}
	}

	// A cache lookup is lock-free. The exclusive cache-index lock exists to
	// serialize WRITERS; a reader that took it would inherit the writer's
	// 12-minute stale-lock recovery bound and stall every job's every cache
	// step behind a crashed holder, which breaks the "fail open to a miss,
	// never hang a job" contract. The commit ordering makes the lock-free read
	// safe: a generation record is written before the pointer that names it and
	// a pointer is set in one atomic metadata write, so the exact-key read below
	// and the single-shot `image-meta list` the prefix scan reads only ever
	// observe a complete pointer to a finished generation, never a pointer to
	// unfinished bookkeeping.
	var exactPointer cachePointer
	ok, err := c.readJSON(ctx, pointerKey(exact), &exactPointer)
	if err != nil {
		return "", "", err
	}
	if ok {
		if exactPointer.Generation == "" ||
			(exactPointer.Key != "" && exactPointer.Key != exact) {
			return "", "", fmt.Errorf("ceph: cache %q has an invalid pointer identity", exact)
		}

		return exact, exactPointer.Generation, nil
	}

	metadata, err := c.cacheIndexMetadata(ctx)
	if err != nil {
		// A cold site has no .cache-index image yet — the writer path creates it
		// under the lock, and a lock-free reader must not. An absent index has no
		// matching generation, so its ENOENT is this lookup's miss, which is also
		// the "fail open to a miss on any error" contract. Only this ENOENT is
		// softened; every other error (I/O, permission, timeout) still surfaces.
		// A destroyed cache POOL raises the same ENOENT and so also reads as a
		// miss here — correct per the contract, and never hidden: it fails every
		// cache WRITE, fails Evict (which reads the index strictly), and fails
		// `billet check`. rbd's error strings cannot tell an absent pool from an
		// absent image, so a read-path probe could not reliably distinguish them.
		if isNoSuchFile(err) {
			return "", "", fmt.Errorf("%w: site has no matching generation for cache %q",
				storecontract.ErrMiss, exact)
		}

		return "", "", err
	}
	for _, prefix := range restorePrefixes {
		var newest time.Time
		var candidateKey string
		for key, value := range metadata {
			if !strings.HasPrefix(key, cacheMetaPrefix+"pointer.") {
				continue
			}
			var pointer cachePointer
			if json.Unmarshal([]byte(value), &pointer) != nil ||
				pointer.Key == "" || pointer.Generation == "" ||
				!strings.HasPrefix(pointer.Key, prefix) {
				continue
			}
			published := pointer.PublishedAt
			if published.IsZero() {
				published = pointer.UsedAt
			}
			if candidateKey == "" || published.After(newest) ||
				(published.Equal(newest) && pointer.Key < candidateKey) {
				candidateKey, newest = pointer.Key, published
			}
		}
		if candidateKey == "" {
			continue
		}

		// The metadata list is a torn multi-page read — rbd fetches image-meta in
		// pages, so a candidate captured on an early page may already have been
		// reaped (pointer removed, then image and generation record deleted)
		// before the list returned. Confirm the chosen key with one atomic
		// point-read and return its current generation, which refuses the one
		// dangerous outcome — a hit naming a generation that no longer exists.
		var confirm cachePointer
		ok, err := c.readJSON(ctx, pointerKey(candidateKey), &confirm)
		if err != nil {
			return "", "", err
		}
		if ok && confirm.Generation != "" && (confirm.Key == "" || confirm.Key == candidateKey) {
			return candidateKey, confirm.Generation, nil
		}

		// This prefix DID match a pointer in the listed view; it was just reaped
		// before the confirm. Do not fall to a lower-priority prefix and return a
		// less-specific cache the atomic read would never have chosen — miss, the
		// tolerated fail-open direction, keeping first-matching-prefix intact.
		return "", "", fmt.Errorf("%w: site has no matching generation for cache %q",
			storecontract.ErrMiss, exact)
	}

	return "", "", fmt.Errorf("%w: site has no matching generation for cache %q",
		storecontract.ErrMiss, exact)
}

type cacheWriter struct {
	Lease  storecontract.WriterLease  `json:"lease"`
	Fence  storecontract.FencingToken `json:"fence"`
	Holder string                     `json:"holder"`
}

type cacheActive struct {
	Key        string    `json:"key"`
	Handle     string    `json:"handle"`
	Generation string    `json:"generation"`
	Expires    time.Time `json:"expires"`
}

func cacheDigest(key string) string {
	digest := sha256.Sum256([]byte(key))

	return hex.EncodeToString(digest[:])
}

func pointerKey(key string) string { return cacheMetaPrefix + "pointer." + cacheDigest(key) }
func writerKey(key string) string  { return cacheMetaPrefix + "writer." + cacheDigest(key) }
func fenceKey(key string) string   { return cacheMetaPrefix + "fence." + cacheDigest(key) }
func activeKey(id string) string   { return cacheMetaPrefix + "active." + id }
func generationKey(key, generation string) string {
	return cacheMetaPrefix + "generation." + cacheDigest(key) + "." + cacheDigest(generation)
}

func (c *Client) cacheIndex() string { return c.cfg.CachePool + "/" + cacheIndexName }

// Current reports the generation named by the cache pointer.
func (c *Client) Current(ctx context.Context, key string) (string, error) {
	if err := checkCacheKey(key); err != nil {
		return "", err
	}

	// Lock-free, for the reason given on Match: the pointer is written in one
	// atomic metadata write after the generation it names exists, so a reader
	// never has to wait out a writer's stale-lock recovery bound to observe a
	// complete pointer.
	var pointer cachePointer
	ok, err := c.readJSON(ctx, pointerKey(key), &pointer)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%w: site has no generation for cache %q", storecontract.ErrMiss, key)
	}

	return pointer.Generation, nil
}

func cacheName(prefix string, now time.Time) (string, error) {
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("ceph: make a cache volume identity: %w", err)
	}

	return fmt.Sprintf("cache-%s-%d-%s", prefix, now.UTC().Unix(), hex.EncodeToString(nonce[:])), nil
}

func checkCacheKey(key string) error {
	if strings.TrimSpace(key) == "" {
		return errors.New("ceph: a cache volume needs a key")
	}

	if strings.TrimSpace(key) != key || strings.ContainsRune(key, 0) {
		return errors.New("ceph: a cache key cannot have surrounding whitespace or a NUL byte")
	}

	return nil
}

func (c *Client) withCacheLock(
	ctx context.Context,
	now time.Time,
	fn func(time.Time) error,
) error {
	workErr, releaseErr := c.withCacheLockReleased(ctx, now, fn)

	return errors.Join(workErr, releaseErr)
}

// withCacheLockReleased is withCacheLock answering the release's error apart, for
// a caller that must not go on while the lock may still be held.
func (c *Client) withCacheLockReleased(
	ctx context.Context,
	now time.Time,
	fn func(time.Time) error,
) (error, error) {
	lockCtx, cancelLock := context.WithTimeout(ctx, cacheLockWaitLimit)
	defer cancelLock()

	started := time.Now()
	elapsed := func() time.Duration {
		if c.cacheLockElapsed != nil {
			return c.cacheLockElapsed()
		}

		return time.Since(started)
	}
	attemptAt := now
	var lock *PublishLock
	for {
		cookie, err := publishCookie(attemptAt)
		if err != nil {
			return err, nil
		}
		lock, err = c.takeLock(lockCtx, c.cacheIndex(), cookie, attemptAt, CacheLockStaleAfter)
		if err == nil {
			break
		}
		if !errors.Is(err, errLockContended) {
			return fmt.Errorf("ceph: take the cache index lock: %w", err), nil
		}

		delay := cacheLockRetryDelay
		if c.cacheLockRetry > 0 {
			delay = c.cacheLockRetry
		}
		timer := time.NewTimer(delay)
		select {
		case <-lockCtx.Done():
			timer.Stop()

			return fmt.Errorf("ceph: wait for the cache index lock: %w", lockCtx.Err()), nil
		case <-timer.C:
		}
		attemptAt = now.Add(elapsed())
	}

	lockedAt := now.Add(elapsed())
	workErr := fn(lockedAt)
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.wait)
	defer cancel()

	return workErr, lock.Release(releaseCtx)
}

func (c *Client) metaGet(
	ctx context.Context,
	image, key string,
) (string, bool, error) {
	out, err := c.rbdCmd(ctx, false, "image-meta", "get", image, key)
	if err != nil {
		if isNoSuchFile(err) {
			return "", false, nil
		}

		return "", false, fmt.Errorf("ceph: read cache metadata %s: %w", key, err)
	}

	return strings.TrimSpace(string(out)), true, nil
}

func (c *Client) metaSet(ctx context.Context, image, key, value string) error {
	if _, err := c.rbdCmd(ctx, false, noBlocklist("image-meta", "set", image, key, value)...); err != nil {
		return fmt.Errorf("ceph: write cache metadata %s: %w", key, err)
	}

	return nil
}

func (c *Client) metaRemove(ctx context.Context, image, key string) error {
	if _, err := c.rbdCmd(ctx, false, noBlocklist("image-meta", "remove", image, key)...); err != nil &&
		!isNoSuchFile(err) {
		return fmt.Errorf("ceph: remove cache metadata %s: %w", key, err)
	}

	return nil
}

func (c *Client) readJSON(ctx context.Context, key string, into any) (bool, error) {
	value, ok, err := c.metaGet(ctx, c.cacheIndex(), key)
	if err != nil || !ok {
		return ok, err
	}

	if err := json.Unmarshal([]byte(value), into); err != nil {
		return false, fmt.Errorf("ceph: cache metadata %s is not valid json", key)
	}

	return true, nil
}

func (c *Client) writeJSON(ctx context.Context, key string, value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("ceph: encode cache metadata %s: %w", key, err)
	}

	return c.metaSet(ctx, c.cacheIndex(), key, string(encoded))
}

// cacheImageFeatures are the features every cache volume and generation gets:
// Ceph's own defaults, named rather than inherited from whatever the cluster's
// rbd_default_features says.
//
// OBJECT-MAP IS THE ONE THAT MATTERS, because without it a deletion cannot know
// which objects exist and removes every one the image's size could hold. A
// discarded 100 GiB volume with 100 MiB written took 237 s to delete with
// `layering` alone and 3.5 s with these, measured on the reference deployment's
// Linux node under load (2026-10-05); a clone given them of a `layering`-only
// parent took 11 s. Created with `layering` alone, and every clone inheriting
// its parent's features, cache volumes kept the node's trash purge deleting
// objects nobody wrote for hours, both OSDs at 99% and every job's IO waiting
// behind it. A clone takes them explicitly, so a chain created before this
// gains them at its next clone.
//
// EXCLUSIVE-LOCK COMES WITH IT, which the kernel holds while a volume is mapped,
// so every command that changes a cache volume runs under noBlocklist: a
// lock an interrupted unmap left behind is broken without blocklisting the
// host's kernel client, the failure recorded for root disks.
const cacheImageFeatures = "layering,exclusive-lock,object-map,fast-diff,deep-flatten"

// Create maps a new unformatted cache volume.
func (c *Client) Create(
	ctx context.Context,
	key string,
	sizeBytes int64,
) (storecontract.Volume, error) {
	if err := checkCacheKey(key); err != nil {
		return storecontract.Volume{}, err
	}

	if sizeBytes <= 0 {
		return storecontract.Volume{}, fmt.Errorf("ceph: cache %q asks for %d bytes", key, sizeBytes)
	}

	name, err := cacheName("v", time.Now())
	if err != nil {
		return storecontract.Volume{}, err
	}

	mebibytes := (sizeBytes + (1 << 20) - 1) / (1 << 20)
	if mebibytes <= 0 {
		return storecontract.Volume{}, fmt.Errorf("ceph: cache %q has an unrepresentable size", key)
	}

	handle := c.cfg.CachePool + "/" + name
	if _, err := c.rbdCmd(ctx, false, "create", handle, "--size", strconv.FormatInt(mebibytes, 10)+"M",
		"--image-feature", cacheImageFeatures); err != nil {
		return storecontract.Volume{}, fmt.Errorf("ceph: create cache volume for %q: %w", key, err)
	}

	// AND THE KEY IT IS FOR, which a clone of the volume copies as it copies the mapper,
	// so a candidate a crash cut short before its own metadata still says whose it is and
	// can be given back (#1523), as a candidate of a cloned volume already could.
	if err := errors.Join(c.markMapper(ctx, handle),
		c.metaSet(ctx, handle, cacheMetaPrefix+"key", cacheDigest(key))); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), MapTimeout)
		defer cancel()

		return storecontract.Volume{}, errors.Join(err, c.discardCacheVolume(cleanupCtx, handle))
	}

	device, err := c.mapCache(ctx, handle)
	if err != nil {
		// ON A CONTEXT OF ITS OWN: the map may have failed because the caller's
		// deadline passed, and a discard on that context could not even ask whether
		// the kernel finished the map, leaving the volume and its mapping behind.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), MapTimeout)
		defer cancel()

		return storecontract.Volume{}, errors.Join(err, c.discardCacheVolume(cleanupCtx, handle))
	}

	return storecontract.Volume{Key: key, Handle: handle, Device: device}, nil
}

// mapperKey is the metadata a node's cache store writes on a writable volume
// before it maps it: which node maps it, the proof SweepKernelMappings needs.
const mapperKey = cacheMetaPrefix + "mapped_by"

// markMapper records this client's owner on a writable volume it is about to
// map, when it has one. ALWAYS AFTER THE CLONE, never inherited: a clone copies
// its parent's metadata, and a generation's names the node that published it.
func (c *Client) markMapper(ctx context.Context, handle string) error {
	if c.owner == "" {
		return nil
	}

	return c.metaSet(ctx, handle, mapperKey, c.owner)
}

func (c *Client) mapCache(ctx context.Context, handle string) (string, error) {
	out, err := c.rbdMap(ctx, handle)
	if err != nil {
		return "", fmt.Errorf("ceph: map cache volume %s: %w", handle, err)
	}

	device := strings.TrimSpace(string(out))
	if !strings.HasPrefix(device, "/dev/rbd") {
		return "", fmt.Errorf("ceph: %s answered %s when asked to map a cache volume", c.bin,
			bounded(device))
	}

	return device, nil
}

// AcquireWriter issues a short-lived cache writer lease and a newer fencing token.
func (c *Client) AcquireWriter(
	ctx context.Context,
	key, holder string,
	ttl time.Duration,
) (storecontract.WriterLease, storecontract.FencingToken, error) {
	return c.acquireWriterAt(ctx, key, holder, ttl, time.Now())
}

func (c *Client) acquireWriterAt(
	ctx context.Context,
	key, holder string,
	ttl time.Duration,
	now time.Time,
) (storecontract.WriterLease, storecontract.FencingToken, error) {
	if err := checkCacheKey(key); err != nil {
		return storecontract.WriterLease{}, 0, err
	}

	if strings.TrimSpace(holder) == "" || ttl <= 0 {
		return storecontract.WriterLease{}, 0, errors.New("ceph: a cache writer needs a holder and a positive lifetime")
	}

	var issued cacheWriter
	err := c.withCacheLock(ctx, now, func(lockedAt time.Time) error {
		var current cacheWriter
		if ok, err := c.readJSON(ctx, writerKey(key), &current); err != nil {
			return err
		} else if ok && lockedAt.Before(current.Lease.Expires) {
			return &storecontract.WriterHeldError{
				Key: key, Holder: current.Holder, Expires: current.Lease.Expires,
			}
		}

		fence, err := c.issuedFence(ctx, key)
		if err != nil {
			return err
		}

		if fence == math.MaxUint64 {
			return fmt.Errorf("ceph: cache %q exhausted its fencing tokens", key)
		}

		id, err := cacheName("w", lockedAt)
		if err != nil {
			return err
		}

		issued = cacheWriter{
			Lease:  storecontract.WriterLease{Key: key, ID: id, Expires: lockedAt.Add(ttl)},
			Fence:  storecontract.FencingToken(fence + 1),
			Holder: holder,
		}

		if err := c.metaSet(ctx, c.cacheIndex(), fenceKey(key),
			strconv.FormatUint(uint64(issued.Fence), 10)); err != nil {
			return err
		}

		return c.writeJSON(ctx, writerKey(key), issued)
	})

	return issued.Lease, issued.Fence, err
}

// ReleaseWriter removes exactly the recorded writer it is handed, under the
// cache index lock so it cannot interleave with an acquisition.
func (c *Client) ReleaseWriter(
	ctx context.Context,
	lease storecontract.WriterLease,
	fence storecontract.FencingToken,
) error {
	return c.releaseWriterAt(ctx, lease, fence, time.Now())
}

func (c *Client) releaseWriterAt(
	ctx context.Context,
	lease storecontract.WriterLease,
	fence storecontract.FencingToken,
	now time.Time,
) error {
	if err := checkCacheKey(lease.Key); err != nil {
		return err
	}
	if strings.TrimSpace(lease.ID) == "" || fence == 0 {
		return errors.New("ceph: a writer release needs the lease and fence that were issued")
	}

	return c.withCacheLock(ctx, now, func(time.Time) error {
		var current cacheWriter
		ok, err := c.readJSON(ctx, writerKey(lease.Key), &current)
		if err != nil {
			return err
		}
		// The same triple PublishCAS checks, so a newer writer's record is never
		// cleared; a record that is not ours leaves the key already free of this
		// lease. The fence key is deliberately not touched.
		if !ok || current.Lease.ID != lease.ID ||
			!current.Lease.Expires.Equal(lease.Expires) || current.Fence != fence {
			return nil
		}

		return c.metaRemove(ctx, c.cacheIndex(), writerKey(lease.Key))
	})
}

// Snapshot verifies a quiesced volume and turns it into an immutable candidate.
func (c *Client) Snapshot(
	ctx context.Context,
	volume storecontract.Volume,
) (storecontract.Candidate, error) {
	return c.snapshotAt(ctx, volume, time.Now())
}

func (c *Client) snapshotAt(
	ctx context.Context,
	volume storecontract.Volume,
	now time.Time,
) (storecontract.Candidate, error) {
	return c.snapshotNamedAt(ctx, volume, now, "")
}

// CandidateName names the candidate a SnapshotAs of a volume of key will make: a
// generation's name, `cache-g-<second>-<24 hex>`, which nothing holds yet, so a caller
// records it before the candidate exists and can discard it whatever happens next
// (#1523).
func (c *Client) CandidateName(key string) (string, error) {
	if err := checkCacheKey(key); err != nil {
		return "", err
	}

	return cacheName("g", c.now())
}

// SnapshotAs is Snapshot, making the candidate under name, which CandidateName gave.
//
// A NAME THE POOL ALREADY LISTS IS REFUSED BEFORE ANYTHING IS DONE, and a clone that
// finds its name taken leaves that image alone: a failed snapshot's cleanup removes
// its candidate, and a name given twice would otherwise have it remove an image this
// call never made, a published generation among them.
func (c *Client) SnapshotAs(
	ctx context.Context,
	volume storecontract.Volume,
	name string,
) (storecontract.Candidate, error) {
	return c.snapshotAsAt(ctx, volume, name, time.Now())
}

func (c *Client) snapshotAsAt(
	ctx context.Context,
	volume storecontract.Volume,
	name string,
	now time.Time,
) (storecontract.Candidate, error) {
	if kind, _, ok := cacheImageName(name); !ok || kind != "g" {
		return storecontract.Candidate{}, fmt.Errorf("ceph: %s is not a name CandidateName gives",
			bounded(name))
	}

	handle := c.cfg.CachePool + "/" + name
	if _, err := c.rbdCmd(ctx, true, "info", handle); err == nil {
		return storecontract.Candidate{}, fmt.Errorf("ceph: candidate %s already exists, so it is not made "+
			"again", handle)
	} else if !isNoSuchFile(err) {
		return storecontract.Candidate{}, fmt.Errorf("ceph: tell whether candidate %s exists: %w", handle, err)
	}

	return c.snapshotNamedAt(ctx, volume, now, name)
}

// snapshotNamedAt is Snapshot and SnapshotAs; an empty name names the candidate here.
func (c *Client) snapshotNamedAt(
	ctx context.Context,
	volume storecontract.Volume,
	now time.Time,
	name string,
) (storecontract.Candidate, error) {
	if err := checkCacheKey(volume.Key); err != nil {
		return storecontract.Candidate{}, err
	}

	if !c.isCacheVolume(volume.Handle) || volume.Device == "" {
		return storecontract.Candidate{}, errors.New("ceph: a candidate must come from a mapped cache volume")
	}

	// THE DEVICE IS PROVED BEFORE IT IS READ OR UNMAPPED. A failed snapshot unmaps
	// and discards its volume, and a retry from the recorded number then checked
	// whatever the kernel had given that number since: on 2026-11-04 another job's
	// running root disk, called "not clean" for that job's writes, with an unmap of
	// it next had it looked clean. In the seven days before, 2,132 such retries
	// followed 153 real failures, each until the publication's window ended.
	device, err := c.MappedDevice(ctx, volume)
	if err != nil {
		return storecontract.Candidate{}, fmt.Errorf("ceph: find the device of cache %q before "+
			"publication: %w", volume.Key, err)
	}

	filesystem, err := c.verify(ctx, device)
	if err != nil {
		return storecontract.Candidate{}, fmt.Errorf("ceph: verify cache %q before publication: %w",
			volume.Key, err)
	}

	if err := filesystem.Valid(); err != nil {
		return storecontract.Candidate{}, err
	}

	depth, err := c.nextCacheCloneDepth(ctx, volume)
	if err != nil {
		return storecontract.Candidate{}, err
	}
	if err := c.withCacheLock(ctx, now, func(lockedAt time.Time) error {
		now = lockedAt

		return c.metaSet(ctx, volume.Handle, cacheMetaPrefix+"used_at",
			now.UTC().Format(time.RFC3339Nano))
	}); err != nil {
		return storecontract.Candidate{}, err
	}
	if err := c.unmapDevice(ctx, device, volume.Handle); err != nil {
		return storecontract.Candidate{}, err
	}

	generationName, err := cacheName("s", now)
	if err != nil {
		return storecontract.Candidate{}, c.cleanupSnapshotFailure(ctx, volume, "", "", err)
	}

	_, generation, _ := strings.Cut(generationName, "cache-s-")
	stage := volume.Handle + "@" + generation
	if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "create", stage)...); err != nil {
		return storecontract.Candidate{}, c.cleanupSnapshotFailure(ctx, volume, stage, "",
			fmt.Errorf("ceph: snapshot cache %q: %w", volume.Key, err))
	}

	candidateName := name
	if candidateName == "" {
		candidateName, err = cacheName("g", now)
		if err != nil {
			return storecontract.Candidate{}, c.cleanupSnapshotFailure(ctx, volume, stage, "", err)
		}
	}

	handle := c.cfg.CachePool + "/" + candidateName
	if depth >= maxCacheCloneDepth {
		if err := c.compactCacheCandidate(ctx, stage, handle, generation); err != nil {
			return storecontract.Candidate{}, c.cleanupSnapshotFailure(
				ctx, volume, stage, madeUnless(err, handle), err,
			)
		}
		depth = 0
	} else {
		if _, err := c.rbdCmd(ctx, false, "clone", stage, handle, "--image-feature", cacheImageFeatures); err != nil {
			err = nameTaken(err)

			return storecontract.Candidate{}, c.cleanupSnapshotFailure(ctx, volume, stage, madeUnless(err, handle),
				fmt.Errorf("ceph: clone immutable candidate for %q: %w", volume.Key, err))
		}

		if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "create", handle+"@"+generation)...); err != nil {
			return storecontract.Candidate{}, c.cleanupSnapshotFailure(ctx, volume, stage, handle,
				fmt.Errorf("ceph: freeze immutable candidate for %q: %w", volume.Key, err))
		}
	}

	if err := c.verifyCandidate(ctx, handle, generation, filesystem); err != nil {
		return storecontract.Candidate{}, c.cleanupSnapshotFailure(ctx, volume, stage, handle, err)
	}
	filesystem.CheckedAsPublished = true

	for key, value := range map[string]string{
		cacheMetaPrefix + "key":        cacheDigest(volume.Key),
		cacheMetaPrefix + "generation": generation,
		cacheMetaPrefix + "lineage":    strconv.Itoa(depth),
		cacheMetaPrefix + "used_at":    now.UTC().Format(time.RFC3339Nano),
	} {
		if err := c.metaSet(ctx, handle, key, value); err != nil {
			return storecontract.Candidate{}, c.cleanupSnapshotFailure(ctx, volume, stage, handle, err)
		}
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "rm", stage)...); err != nil {
		return storecontract.Candidate{}, c.cleanupSnapshotFailure(ctx, volume, stage, handle,
			fmt.Errorf("ceph: remove cache staging snapshot: %w", err))
	}

	if err := c.retireCacheImage(ctx, volume.Handle); err != nil {
		return storecontract.Candidate{}, c.cleanupSnapshotFailure(ctx, volume, "", handle, err)
	}
	if volume.Lease.ID != "" {
		if err := c.withCacheLock(ctx, now, func(lockedAt time.Time) error {
			var pointer cachePointer
			ok, err := c.readJSON(ctx, pointerKey(volume.Key), &pointer)
			if err != nil {
				return err
			}
			// REFRESH BEFORE RELEASING THE ACTIVE LEASE. Eviction takes this same
			// lock, so the expected pointer remains protected through the bounded
			// Snapshot-to-PublishCAS handoff even after a long-running job.
			if ok && pointer.Generation == volume.Generation {
				pointer.UsedAt = lockedAt.UTC()
				if pointer.RetentionHours == 0 {
					pointer.RetentionHours = retentionHours(volume.Key)
				}
				if err := c.writeJSON(ctx, pointerKey(volume.Key), pointer); err != nil {
					return err
				}
			}

			return c.metaRemove(ctx, c.cacheIndex(), activeKey(volume.Lease.ID))
		}); err != nil {
			return storecontract.Candidate{}, c.cleanupSnapshotFailure(ctx, volume, "", handle, err)
		}
	}

	return storecontract.Candidate{
		Key: volume.Key, Generation: generation, Handle: handle, Filesystem: filesystem,
	}, nil
}

func (c *Client) nextCacheCloneDepth(ctx context.Context, volume storecontract.Volume) (int, error) {
	if volume.Generation == "" {
		return 1, nil
	}

	depth := maxCacheCloneDepth
	err := c.withCacheLock(ctx, time.Now(), func(time.Time) error {
		value, found, err := c.metaGet(ctx, volume.Handle, cacheMetaPrefix+"lineage")
		if err != nil {
			return err
		}
		if !found {
			// A writable clone made before lineage was recorded is compacted rather
			// than assigned a guessed depth.
			return nil
		}

		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 0 || parsed > maxCacheCloneDepth {
			return fmt.Errorf("ceph: cache %q generation %q has invalid lineage depth %q",
				volume.Key, volume.Generation, bounded(value))
		}
		depth = parsed + 1

		return nil
	})

	return depth, err
}

func (c *Client) compactCacheCandidate(
	ctx context.Context,
	source, destination, generation string,
) error {
	// The published pointer remains unchanged throughout.
	if err := c.compactCacheImage(ctx, source, destination); err != nil {
		return err
	}
	if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "create", destination+"@"+generation)...); err != nil {
		return fmt.Errorf("ceph: freeze compacted cache candidate: %w", err)
	}

	return nil
}

// verifyCandidate checks the filesystem a clone of a frozen candidate will hold,
// read from the cluster through a read-only device of its own, and requires it
// to be the filesystem verified before the candidate was made.
//
// THE SOURCE'S CHECK DOES NOT PROVE THE CANDIDATE. It reads through the kernel
// device that wrote the volume, and a compacted candidate is made after it. On 2026-10-05 a compaction published a Go cache generation holding 4 MiB of
// data, whose journal superblock e2fsck calls corrupt (exit 12, measured
// 2026-10-13). Every clone of it failed to mount for eight days, and every merge
// into it failed, so nothing replaced it.
func (c *Client) verifyCandidate(
	ctx context.Context, handle, generation string, source storecontract.Filesystem,
) error {
	return c.withGenerationMap(ctx, handle, generation, func(device string) error {
		filesystem, err := c.verify(ctx, device)
		if err != nil {
			return fmt.Errorf("ceph: verify candidate %s@%s as published: %w", handle, generation, err)
		}
		if filesystem.UUID != source.UUID {
			return fmt.Errorf("ceph: candidate %s@%s holds filesystem %s, not the %s verified before "+
				"it was made", handle, generation, bounded(filesystem.UUID), bounded(source.UUID))
		}

		return nil
	})
}

// compactCacheImage makes destination hold what the snapshot source holds and
// depend on nothing: a clone of it, flattened.
//
// NEVER `rbd cp`. Of a snapshot of a clone with object-map, which every cache
// image has carried since #394, it copies that clone's own layer, leaves every
// object only a parent holds as zeros, and exits 0: from a chain whose snapshot
// used 24 MiB of 244 it copied 24, and e2fsck answered 4, 8 or 12 (Ceph 20.2.0,
// kernel 7.0, 2026-11-04). The check of the candidate refused each one, so a key
// whose lineage reached this limit never published again: a generation gains two
// levels each publication, and on the reference node the keys at lineage 7 are the
// ones in use, its Docker image stores and build caches, whose publications its
// journal never shows from 2026-10-24 on. The same copy of a clone without
// object-map, or of the clone's head, is whole. A clone and a flatten of the same
// snapshot are whole and stay sparse; `rbd deep cp --flatten` is whole too, and
// wrote 40 GiB for a 20 GiB image holding 980 MiB, where this took 3 s and wrote the
// 980 MiB.
//
// THE CLONE IS ONE LEVEL DEEPER THAN WHAT IT COMPACTS, and that is safe: rbd
// cloned and flattened chains of 24 levels, the same day. Destination is private
// until the caller publishes it, so a crash here alters nothing anyone reads. A
// flatten that fails, its bound included, has its partial image removed here, on a
// context and a bound of its own, because the caller's cleanup runs at the ordinary
// bound and the dead flatten's watcher outlasts that (partialCompactionLimit). Left
// behind, the partial image would keep its parents in the trash for days.
func (c *Client) compactCacheImage(ctx context.Context, source, destination string) error {
	compactCtx, cancelCompact := context.WithTimeout(ctx, cacheCompactionLimit)
	defer cancelCompact()
	// WITH THE CACHE'S FEATURES, because a clone otherwise takes its source's, and
	// a compacted lineage of a `layering`-only volume would stay one.
	if _, err := c.run(compactCtx, c.bin, append(c.identity(), "clone", source, destination,
		"--image-feature", cacheImageFeatures)); err != nil {
		return fmt.Errorf("ceph: compact cache lineage: %w", nameTaken(err))
	}
	if _, err := c.run(compactCtx, c.bin, append(c.identity(),
		noBlocklist("flatten", destination)...)); err != nil {
		return errors.Join(fmt.Errorf("ceph: compact cache lineage: %w", err),
			c.removePartialCompaction(ctx, destination))
	}

	return nil
}

// removePartialCompaction removes a clone whose flatten did not finish. It runs
// once, for its whole bound, since a removal killed early leaves a watcher of its
// own for the next to wait on.
func (c *Client) removePartialCompaction(ctx context.Context, image string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), partialCompactionLimit)
	defer cancel()

	if _, err := c.run(cleanupCtx, c.bin, append(c.identity(), noBlocklist("rm", image)...)); err != nil &&
		!isNoSuchFile(err) {
		return fmt.Errorf("ceph: remove the partial compaction %s, which is left for eviction: %w", image, err)
	}

	return nil
}

// DiscardCandidate removes the candidate name, which SnapshotAs made for key, unless
// the cache index names it (#1523).
//
// WHETHER A RECORD NAMES IT IS READ UNDER THE CACHE LOCK, which PublishCAS holds while
// it writes a generation's record and its pointer: a record naming the candidate is a
// publication that landed, whatever its caller was told, and it is kept. Nothing else
// can name a candidate no publication recorded (a clone is made only of a pointer's or
// a record's generation, and its own publication is the caller's, given up), so once
// that is read the removal needs no lock, and a flattened candidate's, which deletes
// every object it holds, holds no publisher up. A candidate that names another key, or
// that this host maps, is kept and said; one that is gone, or was never made, is
// nothing to remove.
//
// `rbd rm`, AS EVICTION REMOVES A GENERATION, never the trash: rbd refuses an image
// another client has open, which the trash would not.
func (c *Client) DiscardCandidate(ctx context.Context, key, name string) error {
	if err := checkCacheKey(key); err != nil {
		return err
	}

	if kind, _, ok := cacheImageName(name); !ok || kind != "g" {
		return fmt.Errorf("ceph: %s is not a candidate's name", bounded(name))
	}

	handle := c.cfg.CachePool + "/" + name

	// ITS OWN WORD FIRST, which needs no lock and never changes once it is made: a candidate
	// that is not this caller's costs no wait on the lock every writer waits on.
	out, err := c.rbdCmd(ctx, true, "image-meta", "list", handle)
	if err != nil && isNoSuchFile(err) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("ceph: read the metadata of candidate %s: %w", handle, err)
	}

	metadata := map[string]string{}
	if len(trimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &metadata); err != nil || metadata == nil {
			return fmt.Errorf("ceph: %s did not answer with the metadata of %s as a json object", c.bin, handle)
		}
	}

	// THE KEY IT WAS MADE FOR, AND THE NODE, BY A POSITIVE MATCH, as its own record or the
	// one its writer's clone gave it: an image that does not say it is this key's, or this
	// node's when this client maps for one, is never this caller's to remove. One a crash
	// left before either was written is the store's eviction's.
	if made := metadata[cacheMetaPrefix+"key"]; made != cacheDigest(key) {
		return fmt.Errorf("ceph: %s does not say it is a candidate of the key it was given, so it is kept", handle)
	}

	// A CLIENT THAT MAPS FOR NO NODE CAN PROVE NO CANDIDATE ITS OWN, and removes none.
	if c.owner == "" || metadata[mapperKey] != c.owner {
		return fmt.Errorf("ceph: %s does not say this node made it, so it is kept", handle)
	}

	recorded := false
	if err := c.withCacheLock(ctx, time.Now(), func(time.Time) error {
		index, err := c.wholeCacheIndex(ctx)
		if err != nil {
			return err
		}

		recorded = strings.Contains(index, name)

		return nil
	}); err != nil {
		return err
	}

	if recorded {
		return nil
	}

	// EVERY MAPPING OF THE NAME, ANY POOL'S, AND A TABLE THAT CANNOT SAY WHOSE A ROW IS
	// KEEPS IT: the purge before the removal acts whatever rbd then refuses.
	mapped, err := c.mappedHere(ctx, name)
	if err != nil {
		return err
	}

	if mapped {
		return fmt.Errorf("ceph: candidate %s is mapped on this host, so it is kept", handle)
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "purge", handle)...); err != nil && !isNoSuchFile(err) {
		return fmt.Errorf("ceph: purge the snapshots of candidate %s: %w", handle, err)
	}

	if err := c.removeCacheImage(ctx, handle); err != nil {
		if isImageNotEmpty(err) {
			return fmt.Errorf("ceph: a clone still reads candidate %s, so it is kept: %w", handle, err)
		}

		return err
	}

	return nil
}

// errNameTaken is a clone that answered its destination's name was taken (rbd's EEXIST,
// 17, by exit status): an image this call never made.
var errNameTaken = errors.New("the candidate's name was already taken")

// nameTaken marks a clone's failure that says its destination's name was taken; any
// other is returned as it is.
func nameTaken(err error) error {
	if exitedWith(err, 17) {
		return fmt.Errorf("%w: %w", errNameTaken, err)
	}

	return err
}

// madeUnless is the candidate a failed snapshot's cleanup removes: handle, unless the
// clone that would have made it said the name was taken. A later step's failure, its
// freeze's above all, removes the candidate its clone made, whatever that step exited.
func madeUnless(err error, handle string) string {
	if errors.Is(err, errNameTaken) {
		return ""
	}

	return handle
}

func (c *Client) cleanupSnapshotFailure(
	ctx context.Context,
	volume storecontract.Volume,
	stage, candidate string,
	primary error,
) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.wait)
	defer cancel()

	var failures []error
	if candidate != "" {
		if _, err := c.rbdCmd(cleanupCtx, false, noBlocklist("snap", "purge", candidate)...); err != nil &&
			!isNoSuchFile(err) {
			failures = append(failures, err)
		}
		if err := c.removeCacheImage(cleanupCtx, candidate); err != nil {
			failures = append(failures, err)
		}
	}
	if stage != "" {
		if _, err := c.rbdCmd(cleanupCtx, false, noBlocklist("snap", "rm", stage)...); err != nil &&
			!isNoSuchFile(err) {
			failures = append(failures, err)
		}
	}
	if err := c.discardCacheVolume(cleanupCtx, volume.Handle); err != nil {
		failures = append(failures, err)
	}
	if volume.Lease.ID != "" {
		if err := c.withCacheLock(cleanupCtx, time.Now(), func(time.Time) error {
			return c.metaRemove(cleanupCtx, c.cacheIndex(), activeKey(volume.Lease.ID))
		}); err != nil {
			failures = append(failures, err)
		}
	}

	if cleanupErr := errors.Join(failures...); cleanupErr != nil {
		return errors.Join(primary, fmt.Errorf("ceph: clean up failed cache snapshot: %w", cleanupErr))
	}

	return primary
}

// PublishCAS atomically advances one cache pointer under the cluster-wide index lock.
func (c *Client) PublishCAS(
	ctx context.Context,
	key, expected string,
	candidate storecontract.Candidate,
	lease storecontract.WriterLease,
	fence storecontract.FencingToken,
) error {
	return c.publishCASAt(ctx, key, expected, candidate, lease, fence, time.Now())
}

func (c *Client) publishCASAt(
	ctx context.Context,
	key, expected string,
	candidate storecontract.Candidate,
	lease storecontract.WriterLease,
	fence storecontract.FencingToken,
	now time.Time,
) error {
	if err := checkCacheKey(key); err != nil {
		return err
	}

	if candidate.Key != key || candidate.Generation == "" ||
		!strings.HasPrefix(candidate.Handle, c.cfg.CachePool+"/cache-g-") {
		return errors.New("ceph: candidate does not belong to this cache key and pool")
	}

	if err := candidate.Filesystem.Valid(); err != nil {
		return err
	}

	if fence == 0 {
		return fmt.Errorf("%w: fencing token zero authorises nothing", storecontract.ErrConflict)
	}

	// A CANDIDATE MADE BEFORE ITS BYTES WERE CHECKED AS PUBLISHED is checked here,
	// outside the index lock: a publication journaled by an older release
	// resumes after an upgrade without another Snapshot, and a restart in the
	// middle of a publication is how the damaged generation of 2026-10-05 came
	// to be.
	if !candidate.Filesystem.CheckedAsPublished {
		started := time.Now()
		if err := c.verifyCandidate(ctx, candidate.Handle, candidate.Generation, candidate.Filesystem); err != nil {
			return err
		}
		// THE CHECK'S TIME COUNTS AGAINST THE WRITER LEASE: it can wait on another
		// check's slot, and a lease that expired meanwhile authorises nothing.
		now = now.Add(time.Since(started))
	}

	return c.withCacheLock(ctx, now, func(lockedAt time.Time) error {
		var current cachePointer
		pointerExists, err := c.readJSON(ctx, pointerKey(key), &current)
		if err != nil {
			return err
		}
		if pointerExists && current.Generation == candidate.Generation &&
			current.Handle == candidate.Handle && current.WriterID == lease.ID &&
			current.Fence == fence && current.Previous == expected {
			return c.metaRemove(ctx, c.cacheIndex(), writerKey(key))
		}
		if err := lease.ValidAt(key, lockedAt); err != nil {
			return fmt.Errorf("%w: %w", storecontract.ErrConflict, err)
		}

		var currentWriter cacheWriter
		ok, err := c.readJSON(ctx, writerKey(key), &currentWriter)
		if err != nil {
			return err
		}

		if !ok || currentWriter.Lease.ID != lease.ID ||
			!currentWriter.Lease.Expires.Equal(lease.Expires) || currentWriter.Fence != fence {
			return fmt.Errorf("%w: cache %q has a newer writer", storecontract.ErrConflict, key)
		}

		ok, err = c.readJSON(ctx, pointerKey(key), &current)
		if err != nil {
			return err
		}

		actual := ""
		if ok {
			actual = current.Generation
		}

		if actual != expected {
			return &storecontract.PointerMovedError{Key: key, Current: actual, Expected: expected}
		}

		if _, err := c.rbdCmd(ctx, true, "info", candidate.Handle+"@"+candidate.Generation); err != nil {
			return fmt.Errorf("ceph: immutable candidate for cache %q is not present: %w", key, err)
		}

		pointer := cachePointer{
			Key:            key,
			Generation:     candidate.Generation,
			Handle:         candidate.Handle,
			UsedAt:         lockedAt.UTC(),
			PublishedAt:    lockedAt.UTC(),
			RetentionHours: retentionHours(key),
			WriterID:       lease.ID,
			Fence:          fence,
			Previous:       expected,
		}
		// THE GENERATION RECORD FIRST, THE POINTER LAST. A failure before the
		// pointer is an orphan candidate GC can remove; a pointer written first and
		// a record that then failed would return an error after changing the answer
		// readers see, so the caller could retry against an expectation that was no
		// longer true.
		if err := c.writeJSON(ctx, generationKey(key, candidate.Generation), pointer); err != nil {
			return err
		}

		if err := c.writeJSON(ctx, pointerKey(key), pointer); err != nil {
			return err
		}

		return c.metaRemove(ctx, c.cacheIndex(), writerKey(key))
	})
}

// Clone maps a writable clone of a current or explicitly named generation.
func (c *Client) Clone(
	ctx context.Context,
	key, generation string,
) (storecontract.Volume, error) {
	if err := checkCacheKey(key); err != nil {
		return storecontract.Volume{}, err
	}

	now := time.Now()
	var pointer cachePointer
	var active cacheActive
	var leaseID string
	cloneDepth := 0
	compactSource := false

	err := c.withCacheLock(ctx, now, func(lockedAt time.Time) error {
		now = lockedAt

		metadataKey := pointerKey(key)
		if generation != "" {
			metadataKey = generationKey(key, generation)
		}

		ok, err := c.readJSON(ctx, metadataKey, &pointer)
		if err != nil {
			return err
		}

		if !ok {
			return fmt.Errorf("%w: site has no generation for cache %q", storecontract.ErrMiss, key)
		}

		// THE GENERATION'S SNAPSHOT IS ASKED FOR FIRST, before anything is recorded. A
		// record can outlive what it names: eviction purges a generation's snapshot
		// before its `rbd rm`, which a child refuses, and can remove the image and then
		// fail to remove the record. Either is a miss, not an error, and no active
		// record or refreshed pointer should name it; found only by the clone below,
		// after the lock, its cleanup must take the lock again, which an eviction round
		// can hold past the cleanup's bound.
		if _, err := c.rbdCmd(ctx, true, "info", pointer.Handle+"@"+pointer.Generation); err != nil {
			if isNoSuchFile(err) {
				return fmt.Errorf("%w: cache %q generation %s is gone", storecontract.ErrMiss, key,
					bounded(pointer.Handle+"@"+pointer.Generation))
			}

			return fmt.Errorf("ceph: find cache %q generation: %w", key, err)
		}
		if err := c.metaSet(ctx, pointer.Handle, cacheMetaPrefix+"used_at",
			now.UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}

		value, found, err := c.metaGet(ctx, pointer.Handle, cacheMetaPrefix+"lineage")
		if err != nil {
			return err
		}
		if !found {
			// A generation from before lineage tracking may already be at the
			// depth limit. Compact it rather than make another child to keep.
			compactSource = true
		} else {
			parsed, parseErr := strconv.Atoi(value)
			if parseErr != nil || parsed < 0 || parsed > maxCacheCloneDepth {
				return fmt.Errorf("ceph: cache %q generation %q has invalid lineage depth %q",
					key, pointer.Generation, bounded(value))
			}
			compactSource = parsed >= maxCacheCloneDepth
			cloneDepth = parsed + 1
		}

		pointer.UsedAt = now.UTC()
		if pointer.RetentionHours == 0 {
			pointer.RetentionHours = retentionHours(key)
		}
		if err := c.writeJSON(ctx, metadataKey, pointer); err != nil {
			return err
		}
		if generation == "" {
			if err := c.writeJSON(ctx, generationKey(key, pointer.Generation), pointer); err != nil {
				return err
			}
		}

		leaseID, err = cacheName("a", now)
		if err != nil {
			return err
		}

		active = cacheActive{
			Key: key, Handle: pointer.Handle, Generation: pointer.Generation,
			Expires: now.Add(cacheVolumeTTL),
		}
		return c.writeJSON(ctx, activeKey(leaseID), active)
	})
	if err != nil {
		return storecontract.Volume{}, err
	}

	cloneName, err := cacheName("v", now)
	if err != nil {
		return storecontract.Volume{}, err
	}

	handle := c.cfg.CachePool + "/" + cloneName
	source := pointer.Handle + "@" + pointer.Generation
	if compactSource {
		err = c.compactCacheImage(ctx, source, handle)
		cloneDepth = 0
	} else {
		_, err = c.rbdCmd(ctx, false, "clone", source, handle, "--image-feature", cacheImageFeatures)
	}
	if err != nil {
		if isNoSuchFile(err) {
			return storecontract.Volume{}, c.cleanupCloneFailure(ctx, leaseID, handle,
				fmt.Errorf("%w: cache %q generation disappeared before clone",
					storecontract.ErrMiss, key))
		}

		return storecontract.Volume{}, c.cleanupCloneFailure(ctx, leaseID, handle,
			fmt.Errorf("ceph: materialize cache %q: %w", key, err))
	}
	if err := c.metaSet(ctx, handle, cacheMetaPrefix+"lineage", strconv.Itoa(cloneDepth)); err != nil {
		return storecontract.Volume{}, c.cleanupCloneFailure(ctx, leaseID, handle, err)
	}
	if err := c.markMapper(ctx, handle); err != nil {
		return storecontract.Volume{}, c.cleanupCloneFailure(ctx, leaseID, handle, err)
	}

	device, err := c.mapCache(ctx, handle)
	if err != nil {
		return storecontract.Volume{}, c.cleanupCloneFailure(ctx, leaseID, handle, err)
	}

	return storecontract.Volume{
		Key: key, Generation: pointer.Generation, Handle: handle, Device: device,
		Lease: storecontract.ActiveLease{ID: leaseID, Expires: active.Expires},
	}, nil
}

func (c *Client) cleanupCloneFailure(
	ctx context.Context,
	leaseID, handle string,
	primary error,
) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.wait)
	defer cancel()

	volume := storecontract.Volume{
		Handle: handle,
		Lease:  storecontract.ActiveLease{ID: leaseID},
	}
	cleanupErr := c.Discard(cleanupCtx, volume)
	if cleanupErr != nil {
		// A miss is safe to replace with a fresh volume only after cleanup
		// succeeded. Do not leave ErrMiss in the error chain when an orphan may
		// remain, or the attach path will hide this failure by creating again.
		return fmt.Errorf("ceph: clean up failed clone after %s: %w", primary.Error(), cleanupErr)
	}

	return primary
}

// RenewActive extends the protection of a mounted cache clone.
func (c *Client) RenewActive(
	ctx context.Context,
	volume storecontract.Volume,
	until time.Time,
) error {
	now := time.Now()
	if volume.Lease.ID == "" || !now.Before(until) {
		return errors.New("ceph: an active cache renewal needs an identity and a future expiry")
	}

	return c.withCacheLock(ctx, now, func(lockedAt time.Time) error {
		if !lockedAt.Before(until) {
			return errors.New("ceph: an active cache renewal needs an identity and a future expiry")
		}

		var active cacheActive
		ok, err := c.readJSON(ctx, activeKey(volume.Lease.ID), &active)
		if err != nil {
			return err
		}

		if !ok || active.Key != volume.Key || active.Generation != volume.Generation {
			return fmt.Errorf("%w: active cache lease no longer names this volume", storecontract.ErrConflict)
		}

		active.Expires = until.UTC()

		return c.writeJSON(ctx, activeKey(volume.Lease.ID), active)
	})
}

// SizeOf reports a cache clone's provisioned size, as rbd describes it.
func (c *Client) SizeOf(ctx context.Context, volume storecontract.Volume) (int64, error) {
	name := strings.TrimPrefix(volume.Handle, c.cfg.CachePool+"/")
	if name == volume.Handle || !strings.HasPrefix(name, "cache-v-") {
		return 0, errors.New("ceph: refusing to inspect a cache volume outside the configured pool")
	}

	out, err := c.rbdCmd(ctx, true, "info", volume.Handle)
	if err != nil {
		return 0, fmt.Errorf("ceph: inspect cache clone %s: %w", volume.Handle, err)
	}
	var info struct {
		Size int64 `json:"size"`
	}
	if err := json.Unmarshal(out, &info); err != nil || info.Size <= 0 {
		return 0, fmt.Errorf("ceph: %s did not describe %s with a positive size", c.bin, volume.Handle)
	}

	return info.Size, nil
}

// Discard unmaps a writable cache clone and moves it to the cache pool's trash,
// where PurgeTrash deletes it.
func (c *Client) Discard(ctx context.Context, volume storecontract.Volume) error {
	if volume.Handle == "" {
		return nil
	}

	if !c.isCacheVolume(volume.Handle) {
		return fmt.Errorf("ceph: refusing to discard %s: it is not a writable cache volume billet "+
			"named in the configured pool", bounded(volume.Handle))
	}

	if err := c.discardCacheVolume(ctx, volume.Handle); err != nil {
		return err
	}

	if volume.Lease.ID != "" {
		return c.withCacheLock(ctx, time.Now(), func(time.Time) error {
			return c.metaRemove(ctx, c.cacheIndex(), activeKey(volume.Lease.ID))
		})
	}

	return nil
}

// removeCacheImage deletes a cache image with `rbd rm`, which refuses a parent a
// copy-on-write child still reads, or an image still open, before it deletes
// anything. A generation never goes to the trash, where neither is refused.
func (c *Client) removeCacheImage(ctx context.Context, handle string) error {
	if _, err := c.rbdCmd(ctx, false, noBlocklist("rm", handle)...); err != nil && !isNoSuchFile(err) {
		return fmt.Errorf("ceph: remove cache image %s: %w", handle, err)
	}

	c.cacheRemovals.Add(1)

	return nil
}

// discardCacheVolume moves a writable cache volume to the cache pool's trash,
// treating an absent one as success. It refuses every other image.
//
// INTO THE TRASH, NOT `rbd rm`, for the reason removeClone gives: a remove
// deletes every data object before it returns, and under the command's bound it
// was killed partway for most jobs, leaving about 1,260 half-removed volumes in
// the reference deployment's cache pool (#292). PurgeTrash deletes the data off
// the command path.
func (c *Client) discardCacheVolume(ctx context.Context, handle string) error {
	if !c.isCacheVolume(handle) {
		return fmt.Errorf("ceph: refusing to move %s to the trash: only a writable cache volume "+
			"billet named goes there", bounded(handle))
	}

	// UNMAPPED HERE, ON EVERY PATH THAT DISCARDS. `rbd trash mv` ignores watchers,
	// and a volume this host still maps stays in the trash for good: every purge
	// answers EBUSY. A map that timed out is the case that shipped it: on 2026-10-03
	// `rbd device map` passed its bound, the kernel finished the mapping after the
	// failed create had already trashed the volume, and the purge failed on it until
	// the device was unmapped by hand. A device something still holds refuses the
	// unmap, and the volume then stays listed for the next discard to retry.
	name := strings.TrimPrefix(handle, c.cfg.CachePool+"/")

	if err := c.unmapAll(ctx, name); err != nil {
		return fmt.Errorf("ceph: cache volume %s may still be mapped here, so it stays listed: %w",
			handle, err)
	}

	// SNAPSHOTS FIRST, AND A VOLUME THAT KEEPS ONE STAYS LISTED. A failed Snapshot
	// can leave its staging snapshot behind, and in the trash that snapshot makes
	// every `trash rm` answer ENOTEMPTY, which the purge takes for a live child and
	// waits on forever; listed, the next discard purges it.
	if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "purge", handle)...); err != nil && !isNoSuchFile(err) {
		return fmt.Errorf("ceph: purge the snapshots of cache volume %s before the trash: %w",
			handle, err)
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("trash", "mv", handle)...); err != nil && !isNoSuchFile(err) {
		return fmt.Errorf("ceph: move cache volume %s to the trash: %w", handle, err)
	}

	return nil
}

// billetCacheImage matches exactly the names cacheName gives the images billet
// creates in the cache pool: a writable volume (v) or a generation (g), the Unix
// second it was named and a 96-bit nonce.
var billetCacheImage = regexp.MustCompile(`^cache-([vg])-(\d+)-[0-9a-f]{24}$`)

// isCacheVolume reports whether a handle names, in the cache pool, a writable
// cache volume billet created.
func (c *Client) isCacheVolume(handle string) bool {
	name, ok := strings.CutPrefix(handle, c.cfg.CachePool+"/")
	kind, _, named := cacheImageName(name)

	return ok && named && kind == "v"
}

// cacheImageName reports which kind of image billet named (v or g), when it named
// it, and whether billet named it at all.
func cacheImageName(name string) (string, time.Time, bool) {
	match := billetCacheImage.FindStringSubmatch(name)
	if match == nil {
		return "", time.Time{}, false
	}

	// cacheName prints the second with %d, so a spelling it cannot produce, such
	// as a leading zero, is somebody else's.
	seconds, err := strconv.ParseInt(match[2], 10, 64)
	if err != nil || strconv.FormatInt(seconds, 10) != match[2] {
		return "", time.Time{}, false
	}

	return match[1], time.Unix(seconds, 0), true
}

// PurgeTimeout bounds one image's deletion from the trash. A trash removal that
// is cut short resumes on the next purge, with the image still in the trash, so
// this is a bound on how long one call holds, not on how large an image can be.
const PurgeTimeout = 30 * time.Minute

// halfRemovedAfter is how long ago an image must have been named, and
// halfRemovedRecheck how long it must have stayed unopenable, before it is taken
// for a removal cut short. Creating an image lists its name before it writes its
// header, and the longest work that creates one is a lineage's compaction under
// cacheCompactionLimit, so the recheck outlasts that with a margin.
const (
	halfRemovedAfter   = time.Hour
	halfRemovedRecheck = cacheCompactionLimit + 5*time.Minute
)

// trashPurgeWorkers is how many trash deletions one purge pass runs at once. A
// deletion of a disk a job wrote to removes every object it wrote and took up to
// half a minute, and on the reference deployment on 2026-10-03, after #329 let
// the trash be purged every pass, one-at-a-time deletion ran at about the rate
// jobs discard, ten a minute, and a backlog of 950 did not shrink.
const trashPurgeWorkers = 4

// halfRemovedBudget bounds how long one purge pass spends finishing half-removed
// images, after which the pass ends and the next resumes where it stopped. The
// trash goes first in every pass, and each finish takes tens of seconds: on the
// reference deployment on 2026-10-03 a backlog of 1,256 half-removed images held
// one pass for hours while the trash, whose deletes take about a second each,
// grew from 808 entries to 999 and the cache pool reached Ceph's nearfull ratio.
const halfRemovedBudget = 10 * time.Minute

// openableRecheck is how long finishHalfRemoved waits before asking `rbd info`
// again about a cache image it found openable. Each ask is an rbd process, and on
// the reference deployment on 2026-10-12 a pass asked about each of 1,395 live
// generations every ninety seconds. An image whose removal is cut short after an
// openable sighting becomes eligible for its first unopenable sighting this much
// later, then waits for the pass that reaches it, then for the second sighting
// halfRemovedRecheck after the first.
const openableRecheck = halfRemovedRecheck

// trashHeldRecheck is how long PurgeTrash leaves a trash entry a copy-on-write
// child held before asking again when this client has removed no cache image
// since. A child is a generation, and generations leave by `rbd rm`; once one
// another node removed has been gone this long, its writer is asked about by the
// next pass that reaches it. On the reference deployment on 2026-10-12
// the trash held 1,364 retired writers whose generations were live, and asking
// about every one every ninety seconds forked about 1,400 processes a second and
// held the idle package at 94.8 W against 76.9 W between passes.
const trashHeldRecheck = time.Hour

// trashHold is when a deletion found a trash entry held by a child, and how many
// cache images this client had removed before that deletion was asked.
type trashHold struct {
	at       time.Time
	removals uint64
	// golden says the entry is a reclaimed golden, whose children are forks' root
	// disks, and rootPurges how many this client had purged before it was asked.
	golden     bool
	rootPurges uint64
	// settleRefused says a settlement of the entry was refused or failed (#1282): asked again
	// only once trashHeldRecheck has passed.
	settleRefused bool
}

// holdTrash remembers that a child holds a trash entry.
func (c *Client) holdTrash(handle string, hold trashHold) {
	c.trashHeldMu.Lock()
	defer c.trashHeldMu.Unlock()

	if c.trashHeld == nil {
		c.trashHeld = map[string]trashHold{}
	}

	c.trashHeld[handle] = hold
}

// trashHeldDue reports whether a held entry is worth asking about again: a cache
// image has been removed since, or trashHeldRecheck has passed.
//
// A RECLAIMED GOLDEN IS ALSO DUE ONCE A ROOT DISK WAS PURGED SINCE: its children are
// its forks' root disks, which leave the trash rather than by `rbd rm`, and the last
// of them is often purged in the very pass that found the golden held (measured on
// ubuntu-01, 2026-11-30), which would otherwise leave it for an hour.
//
// NO SOONER THAN goldenHeldRecheck after it was last asked, on either count, since a
// busy node purges a root disk nearly every pass and removes cache images between them,
// and every held golden would otherwise be asked again each time. The counter is this
// client's: a fork's disk another node purges makes the golden due here only by the
// hour.
func (c *Client) trashHeldDue(hold trashHold, now time.Time) bool {
	if now.Sub(hold.at) >= trashHeldRecheck {
		return true
	}

	if hold.settleRefused {
		return false
	}

	if hold.golden {
		changed := c.cacheRemovals.Load() != hold.removals || c.rootPurges.Load() != hold.rootPurges

		return changed && now.Sub(hold.at) >= goldenHeldRecheck
	}

	return c.cacheRemovals.Load() != hold.removals
}

// goldenHeldRecheck is the least time between two asks of a held golden that a purged
// root disk made due.
const goldenHeldRecheck = time.Minute

// PurgeTrash deletes the per-job root disks and writable cache volumes discards
// moved to the cache pool's trash, finishes the cache images an `rbd rm` left
// half-removed, and reports how many it deleted.
//
// OFF THE COMMAND PATH and under its own bound, because deleting a large image's
// objects takes minutes. ONLY WHAT BILLET NAMED: a root disk (billet-*), a
// writable cache volume (cacheImageName) or a golden's disk a reclaim moved there
// (goldenTrashName, ReclaimGolden); a generation never reaches the trash
// (removeCacheImage) and a name that is not billet's is never touched. An image
// a copy-on-write child still reads (ENOTEMPTY), which is every retired writer
// whose generation is live and every reclaimed golden a fork still runs from
// (measured, 2026-11-30: exit 39 until the fork is gone), is left for a later
// purge; a builder's clone refused the same way because it carries its capture
// generations is settled by a claim instead (trashclaim.go, #1282); one already gone counts
// as done, and one that fails for any other reason does not stop the rest: each
// failure is reported together at the end.
func (c *Client) PurgeTrash(ctx context.Context) (int, error) {
	// ONE PASS AT A TIME, so a pass never reads the held entries another has
	// taken out to rebuild, and a caller waiting behind a long pass can give up.
	select {
	case c.purgeSlot <- struct{}{}:
		defer func() { <-c.purgeSlot }()
	case <-ctx.Done():
		return 0, ctx.Err()
	}

	// ONE YIELDING BUDGET FOR THE WHOLE PASS, both of its deletion phases.
	budget := newYieldBudget(purgePassYieldMax)

	// A CLAIM A CRASH LEFT IN THE POOL IS FINISHED FIRST, back into the trash this pass lists
	// (#1282).
	claimed := c.finishOwnTrashClaims(ctx)

	purged, failures := c.purgeTrashEntries(ctx, budget)
	failures = append(claimed, failures...)

	finished, unfinished := c.finishHalfRemoved(ctx, budget)

	return purged + finished, errors.Join(append(failures, unfinished...)...)
}

func (c *Client) purgeTrashEntries(ctx context.Context, budget *yieldBudget) (int, []error) {
	out, err := c.rbdCmd(ctx, true, "trash", "list", c.cfg.CachePool)
	if err != nil {
		return 0, []error{fmt.Errorf("ceph: list the cache pool's trash: %w", err)}
	}

	var images []cacheTrashImage
	if err := json.Unmarshal(out, &images); err != nil || images == nil {
		return 0, []error{fmt.Errorf("ceph: %s did not answer with a json trash list", c.bin)}
	}

	type deletion = trashDeletion

	var (
		deletions []deletion
		failures  []error
	)

	// HELD ENTRIES ARE ASKED ABOUT AGAIN ONLY WHEN DUE, and an entry the trash no
	// longer lists is forgotten.
	c.trashHeldMu.Lock()
	held := c.trashHeld
	c.trashHeld = map[string]trashHold{}
	c.trashHeldMu.Unlock()

	now := c.now()

	for _, image := range images {
		if kind, _, ok := cacheImageName(image.Name); !strings.HasPrefix(image.Name, "billet-") &&
			!goldenTrashName(image.Name) && !workspaceTrashName(image.Name) && (!ok || kind != "v") {
			continue
		}

		// A CLAIM'S NAME ONLY FOR THE ENTRY IT ENCODES (#1282): any other entry under one, even
		// one carrying nothing, is not billet's to delete.
		if strings.HasPrefix(image.Name, trashClaimPrefix) {
			if _, claimed, _, ok := parseTrashClaim(image.Name); !ok || claimed != image.ID {
				continue
			}
		}

		if image.ID == "" || strings.ContainsAny(image.ID, "/@") ||
			strings.HasPrefix(image.ID, "-") || strings.TrimSpace(image.ID) != image.ID {
			failures = append(failures, fmt.Errorf("ceph: the trash holds %s under an unusable "+
				"identity %q", image.Name, image.ID))

			continue
		}

		handle := c.cfg.CachePool + "/" + image.ID

		// A DISCARDED CHECKOUT THIS HOST STILL MAPS IS LET GO OF FIRST, by the image's id:
		// a map the kernel finished after the discard's own unmap and watcher check leaves
		// a mapping that keeps the image from being deleted for ever, and nothing else
		// lets go of a workspace's (the kernel-mapping sweep never takes one).
		if workspaceTrashName(image.Name) {
			if err := c.releaseTrashedWorkspace(ctx, image.Name, image.ID); err != nil {
				failures = append(failures, err)

				continue
			}
		}

		if hold, ok := held[handle]; ok && !c.trashHeldDue(hold, now) {
			c.holdTrash(handle, hold)

			continue
		}

		deletions = append(deletions, deletion{name: image.Name, handle: handle})
	}

	// SEVERAL AT ONCE, each under its own PurgeTimeout: the deletions are of
	// different images and independent, and one at a time could not keep up with
	// a busy node's discards (trashPurgeWorkers).
	var (
		mu     sync.Mutex
		purged int
		wg     sync.WaitGroup
		// vanished are deletions rbd answered ENOENT for by its exit status alone,
		// asked about again once the pass's deletions are done.
		vanished []deletion
		absent   []error
	)

	next := make(chan deletion)

	for range min(max(c.purgeWorkers, 1), len(deletions)) {
		wg.Go(func() {
			for d := range next {
				c.waitForQuietIO(ctx, budget)

				// READ BEFORE THE ASK, so a removal racing it makes the entry due.
				removals, rootPurges := c.cacheRemovals.Load(), c.rootPurges.Load()
				hold := trashHold{removals: removals, golden: goldenTrashName(d.name), rootPurges: rootPurges}

				err := c.rbdCmdWithin(ctx, PurgeTimeout, noBlocklist("trash", "rm", d.handle)...)

				// A MOVE INTO THE TRASH THAT WAS INTERRUPTED is finished, then
				// deleted: librbd refuses to remove an entry still marked moving,
				// every pass, for as long as nobody completes the move. One that
				// cannot be finished is reported and held, as one a child holds
				// is, so it is not asked about again every pass.
				if isTrashMovePending(err) {
					id := strings.TrimPrefix(d.handle, c.cfg.CachePool+"/")
					if resumeErr := c.resumeTrashMove(ctx, d.name, id); resumeErr != nil {
						mu.Lock()
						failures = append(failures, fmt.Errorf("ceph: delete %s (%s) from the trash: %w",
							d.name, d.handle, resumeErr))
						hold.at = c.now()
						c.holdTrash(d.handle, hold)
						mu.Unlock()

						continue
					}
					err = c.rbdCmdWithin(ctx, PurgeTimeout, noBlocklist("trash", "rm", d.handle)...)
				}

				// A BUILDER'S CLONE CARRYING ITS CAPTURE GENERATIONS is settled and deleted, not
				// held as one a child reads (#1282, trashclaim.go). One that cannot be settled is
				// reported and held, as one a child holds is.
				if _, settleable := settleableName(d.name); isImageNotEmpty(err) && settleable {
					id := strings.TrimPrefix(d.handle, c.cfg.CachePool+"/")

					settled, settleErr := c.settleCarriedGenerations(ctx, d.name, id)
					if settleErr != nil {
						mu.Lock()
						failures = append(failures, fmt.Errorf("ceph: delete %s (%s) from the trash: %w",
							d.name, d.handle, settleErr))
						// ASKED AGAIN BY THE HOUR, NOT AT EVERY REMOVAL: a settlement refused
						// costs a claim each time it is asked.
						hold.at, hold.settleRefused = c.now(), true
						c.holdTrash(d.handle, hold)
						mu.Unlock()

						continue
					}

					if settled {
						err = c.rbdCmdWithin(ctx, PurgeTimeout, noBlocklist("trash", "rm", d.handle)...)
					}
				}

				mu.Lock()
				switch {
				case err == nil:
					purged++

					if strings.HasPrefix(d.name, "billet-") {
						c.rootPurges.Add(1)
					}
				case isImageNotEmpty(err):
					hold.at = c.now()
					c.holdTrash(d.handle, hold)
				// AN ENOENT BY ITS EXIT STATUS OR ITS WORDS, proved by the trash's listing either
				// way: rbd prints `(2) No such file or directory` for a keyring it cannot find too.
				case exitedWith(err, enoent) || isNoSuchFile(err):
					vanished = append(vanished, d)
					absent = append(absent, fmt.Errorf("ceph: delete %s (%s) from the trash: %w",
						d.name, d.handle, err))
				default:
					failures = append(failures, fmt.Errorf("ceph: delete %s (%s) from the trash: %w",
						d.name, d.handle, err))
				}
				mu.Unlock()
			}
		})
	}

	for _, d := range deletions {
		if ctx.Err() != nil {
			break
		}

		next <- d
	}

	close(next)
	wg.Wait()

	gone, unproved := c.goneFromTrash(ctx, vanished, absent)
	purged += gone
	failures = append(failures, unproved...)

	if err := ctx.Err(); err != nil {
		failures = append(failures, err)
	}

	return purged, failures
}

// enoent is the exit status rbd answers ENOENT with.
const enoent = 2

// trashDeletion is one trash entry a purge deletes: its name and its handle.
type trashDeletion struct{ name, handle string }

// goneFromTrash counts the deletions rbd answered ENOENT for that the trash no
// longer lists, and returns the failure of each it still lists or could not ask
// about.
//
// THE EXIT STATUS ALONE, because the runner reports the last line rbd printed,
// which is its progress line (`Removing image: 0% complete...failed.`), not the
// `(2) No such file or directory` isNoSuchFile matches. On the reference node
// in the 7 days to 2026-11-28, 763 entries failed this way, each once, and none
// was listed afterwards (#951): another purge had deleted it first. A listing is
// the proof, and one that cannot be read proves nothing.
func (c *Client) goneFromTrash(
	ctx context.Context, vanished []trashDeletion, failures []error,
) (int, []error) {
	if len(vanished) == 0 {
		return 0, nil
	}

	// A LISTING WITH AN ENTRY IT CANNOT READ PROVES NO ENTRY GONE: that one could be it.
	images, err := c.trashEntries(ctx)
	if err != nil {
		return 0, failures
	}

	listed := make(map[string]bool, len(images))
	for _, image := range images {
		listed[c.cfg.CachePool+"/"+image.ID] = true
	}

	gone := 0

	var unproved []error

	for i, d := range vanished {
		if listed[d.handle] {
			unproved = append(unproved, failures[i])

			continue
		}

		gone++

		if strings.HasPrefix(d.name, "billet-") {
			c.rootPurges.Add(1)
		}
	}

	return gone, unproved
}

// finishHalfRemoved completes the removals of cache images an `rbd rm` left half
// done, and reports how many it finished.
//
// A REMOVAL CUT SHORT leaves the name listed by `rbd ls` while `rbd info` answers
// ENOENT and the data objects remain, and running `rbd rm` again finishes it
// (measured on root clones, 2026-09-29, #280). THE PROOF IS THAT NOTHING CAN OPEN
// IT: an image without a header cannot be mapped, cloned or read, so no job,
// generation or index record can be using it; and rbd refuses to remove a parent
// with a clone child before it deletes anything, so one left half-removed had no
// child and can acquire none. Only names billet gave its cache images.
//
// NOT AN IMAGE BEING CREATED, which is listed a moment before its header exists.
// Its name must be older than halfRemovedAfter, and it must have been found
// unopenable by an earlier sighting at least halfRemovedRecheck before this one
// on this node's own clock, because the name's time is the creating node's clock. An `rbd info`
// that fails for another reason is could-not-tell: the image is kept, forgotten
// and reported.
func (c *Client) finishHalfRemoved(ctx context.Context, budget *yieldBudget) (int, []error) {
	names, err := c.cacheImages(ctx)
	if err != nil {
		return 0, []error{err}
	}

	c.halfRemovedMu.Lock()
	defer c.halfRemovedMu.Unlock()

	seen := c.halfRemoved
	c.halfRemoved = map[string]time.Time{}

	opened := c.openable
	c.openable = map[string]time.Time{}

	// RESUMED AFTER WHERE THE LAST PASS STOPPED, in name order, so images that
	// keep failing at the front cannot spend every pass's budget ahead of the rest.
	slices.Sort(names)
	if i := slices.IndexFunc(names, func(name string) bool { return name > c.halfRemovedResume }); i > 0 {
		names = slices.Concat(names[i:], names[:i])
	}
	resume := c.halfRemovedResume
	c.halfRemovedResume = ""

	started := c.now()
	finished := 0

	var failures []error

	// A PASS CUT SHORT, by its budget or its context, leaves the rest for the next
	// pass with what this one knew of them, so a second sighting is not lost to
	// the cut and an image found openable is not asked about again early.
	keepFrom := func(i int) {
		for _, rest := range names[i:] {
			if first, ok := seen[rest]; ok {
				c.halfRemoved[rest] = first
			}

			if at, ok := opened[rest]; ok {
				c.openable[rest] = at
			}
		}

		if i > 0 {
			c.halfRemovedResume = names[i-1]
		} else {
			c.halfRemovedResume = resume
		}
	}

	for i, name := range names {
		_, named, ok := cacheImageName(name)
		if !ok || c.now().Sub(named) < halfRemovedAfter {
			continue
		}

		if err := ctx.Err(); err != nil {
			keepFrom(i)

			return finished, append(failures, err)
		}

		if c.now().Sub(started) >= halfRemovedBudget {
			keepFrom(i)

			return finished, failures
		}

		if at, ok := opened[name]; ok && c.now().Sub(at) < openableRecheck {
			c.openable[name] = at

			continue
		}

		handle := c.cfg.CachePool + "/" + name

		if _, err := c.rbdCmd(ctx, true, "info", handle); err == nil {
			c.openable[name] = c.now()

			continue
		} else if !isNoSuchFile(err) {
			// CUT SHORT, NOT COULD-NOT-TELL: this image keeps what it had too. An
			// ENOENT that raced the cancellation is still rbd's answer, and is
			// recorded below.
			if ctx.Err() != nil {
				keepFrom(i)

				return finished, append(failures, ctx.Err())
			}

			failures = append(failures, fmt.Errorf("ceph: could not tell whether %s is half-removed: %w",
				handle, err))

			continue
		}

		// THE SIGHTING'S OWN TIME, taken once rbd has answered, never the pass's:
		// a pass can spend half an hour on the removals before this one.
		sighted := c.now()

		first, ok := seen[name]
		if !ok || sighted.Before(first) {
			c.halfRemoved[name] = sighted

			continue
		}

		if sighted.Sub(first) < halfRemovedRecheck {
			c.halfRemoved[name] = first

			continue
		}

		c.waitForQuietIO(ctx, budget)

		if err := c.rbdCmdWithin(ctx, PurgeTimeout, noBlocklist("rm", handle)...); err != nil &&
			!isNoSuchFile(err) {
			c.halfRemoved[name] = first

			if !isImageNotEmpty(err) {
				failures = append(failures, fmt.Errorf("ceph: finish removing half-removed %s: %w",
					handle, err))
			}

			continue
		}

		c.cacheRemovals.Add(1)

		finished++
	}

	return finished, failures
}

func (c *Client) retireCacheImage(ctx context.Context, handle string) error {
	if !c.isCacheVolume(handle) {
		return fmt.Errorf("ceph: refusing to retire %s: only a writable cache volume billet "+
			"named is retired", bounded(handle))
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("trash", "mv", handle)...); err != nil {
		return fmt.Errorf("ceph: retire cache volume %s: %w", handle, err)
	}

	return nil
}

// Evict removes old, unreferenced generations under the same lock as
// publication, and then moves expired writable volumes to the trash on the proof
// ReclaimOrphans takes.
//
// A GENERATION IS REMOVED WITH `rbd rm`, NEVER THE TRASH. Only the evicting
// host's mappings are checked, so what refuses a generation another node's job
// still has open is rbd's own refusal to remove an image with watchers, which
// `rbd trash mv` does not make. One removal cut short is finished by PurgeTrash
// (finishHalfRemoved).
//
// A WRITABLE VOLUME GOES TO THE TRASH, AFTER THE LOCK. No index record names
// one, and a large volume's `rbd rm` was routinely cut short by the command's
// bound, so eviction takes the positive proof judgeVolumes takes (no session on
// this node, no index record, old by the cluster's clock, no snapshot, no
// mapping here, no watcher, no recent publication) and then `rbd trash mv`, which
// is metadata only. PurgeTrash deletes the data under its own bound. Without a
// session reader (WithCacheSessions) every volume is kept.
//
// A FAILURE ON ONE IMAGE IS REPORTED AND THE PASS GOES ON, so one image rbd
// cannot remove or judge never holds every later one back to the next pass; the
// generations' part stops only at evictionLockBudget.
//
// IT NEVER DELETES FROM THE TRASH UNDER THE LOCK. Every writer waits on the lock,
// and a discarded volume takes minutes to delete, so PurgeTrash does that off it.
// A generation is parented through the retired writer it was published from, so a
// lineage unwinds a writer and a generation at a time: the purge removes the
// writer nothing is cloned from any more, the round its parent generation, the
// next purge that generation's writer. Evict alternates the two, the lock released
// between, purging first because the leaf of a lineage a compaction cut off is a
// writer; it goes on while a round removes a generation (evictionRounds).
//
// THE LOCK BUDGET IS THE PASS'S, NOT EACH ROUND'S. A writer waits for the lock at
// most cacheLockWaitLimit, and nothing queues it, so a writer whose retry is in
// flight when a round releases the lock can miss every gap between rounds; the
// rounds together hold the lock for at most evictionLockBudget, and the next pass
// resumes where the budget stopped this one. Why a pass stopped early, a lock
// whose release failed above all, is reported apart from the per-image failures,
// whose number is capped.
//
// A SUPERSEDED GENERATION OUTLIVES ITS LAST USE BY supersededGrace, NOT THE KEY'S
// RETENTION. Its key's pointer names a newer one, so no new job reads it, and a
// job that does hold it holds an active record or a mapping, which keep it.
func (c *Client) Evict(ctx context.Context, olderThan time.Duration) error {
	if olderThan <= 0 {
		return errors.New("ceph: cache eviction needs a positive inactivity age")
	}

	// A GENERATION MAPPING A CRASH LEFT BEHIND GOES FIRST, because eviction
	// keeps every image this host maps.
	sweep := c.sweepGenerationMaps(ctx, c.cfg.CachePool)
	_, evicted := c.evictInRounds(ctx, olderThan, evictionLockBudget, evictExpired)

	// AFTER THE ROUNDS, which remove the pointers and generation records that
	// otherwise keep a key's fence record, and under a budget of its own; never
	// after a release that may have left the lock held, which every writer waits on.
	var fences error
	if !errors.Is(evicted, errCacheLockMayBeHeld) {
		_, fences = c.CollectFences(ctx)
	}

	return errors.Join(sweep, evicted, fences, c.evictVolumes(ctx, olderThan))
}

// EvictSuperseded removes the superseded generations alone, under the same rounds
// and purges as Evict and a lock budget of supersededSweepBudget: the frequent
// sweep a key published from every job needs, beside the full pass.
//
// THE FULL PASS CANNOT KEEP UP WITH SUCH A KEY. It runs every six hours with five
// minutes of the lock over every generation in the pool, and on the reference
// deployment on 2026-11-08 the pool held about 4,300, nearly all one per Actions
// cache key, so a pass reached about 1,100 of them before its budget ran out and
// the Go build cache's superseded generations about once a day, while that key
// published about thirteen an hour: the pool grew by 1.2 TiB in twelve hours.
// Which generations are superseded is read from the index alone, so the sweep asks
// rbd only about those, does none of the index bookkeeping the full pass does, and
// keeps a resume point of its own, so slow failures at the front of its order
// cannot spend every sweep's budget.
func (c *Client) EvictSuperseded(ctx context.Context) error {
	_, err := c.evictInRounds(ctx, supersededGrace, supersededSweepBudget, evictSuperseded)

	return err
}

// PressureReport is what one pressure sweep read and did.
type PressureReport struct {
	// Fill is the cache pool's `percent_used`, 0 to 1, as Ceph answered it.
	Fill float64
	// Threshold is pressureFill, the fill past which the sweep evicts.
	Threshold float64
	// Evicted is how many generations the sweep removed ahead of their retention.
	Evicted int
}

// Pressed says the pool was past its threshold, so the sweep evicted what it could.
// A report without a threshold, which no reading produced, is never pressed.
func (r PressureReport) Pressed() bool { return r.Threshold > 0 && r.Fill >= r.Threshold }

// EvictUnderPressure removes, while the cache pool is past pressureFill, the
// generations nothing holds that have gone unused longest, ahead of their
// retention, under pressureSweepBudget of the cache lock, with the pointers naming
// them; the trashed writers they leave are purged between its rounds, as in every
// pass. Below the threshold it removes nothing. A fill it cannot read is an error
// and removes nothing: pressure is never assumed.
func (c *Client) EvictUnderPressure(ctx context.Context) (PressureReport, error) {
	report := PressureReport{Threshold: pressureFill}

	fill, err := c.cachePoolFill(ctx)
	if err != nil {
		return report, err
	}

	report.Fill = fill
	if !report.Pressed() {
		return report, nil
	}

	c.prunePressureDeferred()
	c.prunePressureLineage()

	report.Evicted, err = c.evictInRounds(ctx, pressureIdle, pressureSweepBudget, evictPressure)
	c.deferPressureTried()

	return report, err
}

// PressureFill is the cache pool's fill past which eviction stops waiting for
// retention, for a report that says how close the pool is to it.
const PressureFill = pressureFill

// CachePoolFill is the cache pool's fill as eviction reads it, for `billet check`
// to say how full the pool is before Ceph's nearfull warning does (#798).
func (c *Client) CachePoolFill(ctx context.Context) (float64, error) {
	return c.cachePoolFill(ctx)
}

// cachePoolFill is the cache pool's `percent_used` from `ceph df`: its share of
// the room the fullest OSD it maps to can still take, which is what nearfull and
// full are measured against.
func (c *Client) cachePoolFill(ctx context.Context) (float64, error) {
	out, err := c.cephCmd(ctx, true, "df")
	if err != nil {
		return 0, fmt.Errorf("ceph: read how full the cache pool is: %w", err)
	}

	var df struct {
		Pools []struct {
			Name  string `json:"name"`
			Stats struct {
				PercentUsed *float64 `json:"percent_used"`
			} `json:"stats"`
		} `json:"pools"`
	}
	if err := json.Unmarshal(out, &df); err != nil {
		return 0, fmt.Errorf("ceph: %s did not describe the pools as json; is it the ceph command?", c.ceph)
	}

	for _, pool := range df.Pools {
		if pool.Name != c.cfg.CachePool {
			continue
		}

		fill := pool.Stats.PercentUsed
		if fill == nil || *fill < 0 || *fill > 1 {
			return 0, fmt.Errorf("ceph: `ceph df` gave pool %s no fill between 0 and 1", c.cfg.CachePool)
		}

		return *fill, nil
	}

	return 0, fmt.Errorf("ceph: `ceph df` does not list pool %s", c.cfg.CachePool)
}

// supersededSweepBudget is how long one superseded sweep starts new work under the
// cache lock, its rounds together. As in the full pass, the removal in hand when it
// is spent finishes under the command bound, so a writer waits this long plus at
// most one removal; a removal takes a few seconds, so this is several a sweep.
const supersededSweepBudget = 30 * time.Second

// evictInRounds alternates the trash purge, outside the cache lock, with rounds of
// evictGenerations under it, while a round removes a generation, the rounds holding
// the lock for at most budget together; mode says which generations a round may
// take. It reports how many its rounds removed.
func (c *Client) evictInRounds(
	ctx context.Context, olderThan, budget time.Duration, mode evictMode,
) (int, error) {
	// EVERY ROUND'S FAILURES ARE KEPT, once each: a later round that succeeds has not
	// retried what an earlier one could not finish.
	var failures evictionFailures
	seen := map[string]bool{}
	keep := func(err error) {
		if err != nil && !seen[err.Error()] {
			seen[err.Error()] = true
			failures.add(err)
		}
	}

	var stopped error
	remaining := budget
	removed := 0

	for round := range evictionRounds {
		// A WRITER WAITING ON THE LOCK USUALLY TAKES IT BETWEEN ROUNDS: a purge that
		// finds nothing to delete would otherwise hand it straight back to eviction.
		// The pass's budget, not this gap, is what bounds the writer's wait.
		if round > 0 && !sleepFor(ctx, evictionRoundGap(c.cacheLockRetry)) {
			stopped = ctx.Err()

			break
		}

		if _, err := c.PurgeTrash(ctx); err != nil {
			keep(fmt.Errorf("ceph: purge the trash between eviction rounds: %w", err))
		}

		var r evictionRound
		var held time.Time

		taken, release := c.withCacheLockReleased(ctx, time.Now(), func(now time.Time) error {
			held = c.now()
			r = c.evictGenerations(ctx, olderThan, now, remaining, mode)

			return nil
		})
		removed += r.removed
		for _, err := range r.failures {
			keep(err)
		}
		// FROM THE MOMENT THE LOCK WAS HELD TO THE RETURN OF ITS RELEASE, which still
		// holds it while it removes the heartbeat and the lock. Release is not
		// reserved for: what a writer waits, cacheLockWaitLimit, is more than twice
		// the budget.
		if !held.IsZero() {
			remaining -= c.now().Sub(held)
		}

		// A LOCK WHOSE RELEASE FAILED MAY STILL BE HELD, and every writer waits on it,
		// so no further round runs; the lock's stale age recovers it.
		if release != nil {
			stopped = errors.Join(r.stop, fmt.Errorf("ceph: eviction stopped, %w: %w",
				errCacheLockMayBeHeld, release))

			break
		}
		if taken != nil || r.stop != nil {
			stopped = errors.Join(taken, r.stop)

			break
		}
		if r.removed == 0 || remaining <= 0 || ctx.Err() != nil {
			break
		}
	}

	return removed, errors.Join(stopped, failures.err())
}

// errCacheLockMayBeHeld means a release of the cache lock failed, so the lock may
// still be held and nothing more of the pass takes it.
var errCacheLockMayBeHeld = errors.New("the cache lock may still be held")

// evictionRound is what one round of eviction did under the cache lock.
type evictionRound struct {
	removed int
	// stop is why the round ended before its last generation, nil when it did not.
	stop error
	// failures are the generations the round could not remove or judge.
	failures []error
}

// evictionRoundGap is how long eviction leaves the cache lock free between rounds:
// several of a waiting writer's retries.
func evictionRoundGap(retry time.Duration) time.Duration {
	if retry <= 0 {
		retry = cacheLockRetryDelay
	}

	return 4 * retry
}

// evictionRounds bounds how many times one eviction pass alternates removing
// generations and purging the writers they leave unparented. A lineage is
// compacted at maxCacheCloneDepth levels, a writer and a generation per
// publication, so a lineage a compaction cut off is at most half that many
// generations deep, and each round unwinds one.
const evictionRounds = maxCacheCloneDepth

// supersededGrace is how long a generation its key's pointer has moved past is
// kept after its last use. What it covers is a job that read the old pointer,
// lock-free, and asks to clone that generation a moment later; one that loses
// that race is answered with a miss. On the reference deployment on 2026-11-07 a
// Go build cache published from every job held 845 generations under the
// seven-day retention, 2.7 TiB, and the trashed writers between them 3.3 TiB more
// (#799).
const supersededGrace = time.Hour

// evictMode is which generations a round of eviction may take.
type evictMode int

const (
	// evictExpired is the full pass: every generation unused for its key's
	// retention, with the index bookkeeping.
	evictExpired evictMode = iota
	// evictSuperseded is the frequent sweep: the generations a key has moved past.
	evictSuperseded
	// evictPressure is eviction while the pool is short of room: any generation
	// nothing holds, least recently used first, whatever its retention.
	evictPressure
)

// pressureFill is the cache pool's fill, as Ceph's `percent_used` gives it,
// past which eviction stops waiting for retention.
//
// RETENTION ALONE DID NOT BOUND THE POOL. An Actions cache key named for each
// commit adds a generation per run that nothing reads again, and seven days of
// them filled the reference deployment's pool: on 2026-11-12 one CI build cache of
// about 1.56 GB a run held about 3.9 TB of a 4.9 TiB pool, `percent_used` read
// 0.885, and the fuller of its two OSDs passed Ceph's 85% nearfull, 10 points
// short of the full ratio at which every guest's root disk stops writing.
// GitHub's own cache bounds a repository by size and evicts the least recently
// used; this bounds the pool by the room Ceph says it has. `percent_used` is the
// pool's share of what the fullest OSD can still take, so 0.75 starts well before
// nearfull.
const pressureFill = 0.75

// pressureIdle is how long a generation must have gone unused before pressure
// may take it: as supersededGrace, a job that read its key's pointer, lock-free, a
// moment ago may be about to clone it.
const pressureIdle = supersededGrace

// pressureSweepBudget is how long one pressure sweep holds the cache lock, its
// rounds together: about the full pass's reach per minute, every ten minutes
// while the pool stays past pressureFill.
const pressureSweepBudget = 2 * time.Minute

// pressureRetryAfter is how long pressure leaves a generation it could not
// remove before trying it again. Pressure always starts from the least recently
// used, so without it a few slow failures at the front would spend every sweep's
// budget and reach nothing behind them.
const pressureRetryAfter = time.Hour

// pressureDeferredAt says pressure tried handle and could not remove it within
// the last pressureRetryAfter, forgetting a deferral that has run out. Both ends
// read this process's own clock, never a cluster's.
func (c *Client) pressureDeferredAt(handle string) bool {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()

	until, ok := c.pressureDeferred[handle]
	if ok && !c.now().Before(until) {
		delete(c.pressureDeferred, handle)

		return false
	}

	return ok
}

// prunePressureDeferred forgets every deferral that has run out, so one for a
// generation no sweep asks about again, removed by another pass or no longer a
// candidate, does not stay in the map for the life of the process.
func (c *Client) prunePressureDeferred() {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()

	now := c.now()
	for handle, until := range c.pressureDeferred {
		if !now.Before(until) {
			delete(c.pressureDeferred, handle)
		}
	}
}

// notePressureTried records that the sweep in hand tried handle, and whether it
// removed it.
func (c *Client) notePressureTried(handle string, gone bool) {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()

	if gone {
		delete(c.pressureTried, handle)

		return
	}

	if c.pressureTried == nil {
		c.pressureTried = map[string]bool{}
	}

	c.pressureTried[handle] = true
}

// deferPressureTried leaves what the sweep that just ended tried and did not
// remove out of pressure's sweeps for pressureRetryAfter, and starts the next
// sweep's record empty.
func (c *Client) deferPressureTried() {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()

	if len(c.pressureTried) > 0 && c.pressureDeferred == nil {
		c.pressureDeferred = map[string]time.Time{}
	}

	until := c.now().Add(pressureRetryAfter)
	for handle := range c.pressureTried {
		c.pressureDeferred[handle] = until
	}

	c.pressureTried = nil
}

// pressureLineageKept is how long pressure remembers a generation it proved
// published: the longest retention any key has, after which the full pass takes
// it if it is still there.
const pressureLineageKept = 8 * 24 * time.Hour

// lineageKey names one generation of one cache key in pressureLineage.
func lineageKey(key, generation string) string { return key + "\x00" + generation }

// notePressureLineage records, as each record of a generation pressure removed
// says, the generation its key's pointer named when that one was published:
// PublishCAS writes a record only while the pointer names what the record calls
// Previous, so that generation's publication completed. It is the next of the
// lineage behind the removed one, which pressure may take with no pointer naming
// it.
func (c *Client) notePressureLineage(records []cachePointer) {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()

	now := c.now()
	for i := range records {
		record := &records[i]
		if record.Key == "" || record.Previous == "" {
			continue
		}

		if c.pressureLineage == nil {
			c.pressureLineage = map[string]time.Time{}
		}

		c.pressureLineage[lineageKey(record.Key, record.Previous)] = now
	}
}

// inPressureLineage says every one of a generation's records, of which it has at
// least one, names a generation of its key that notePressureLineage proved
// published. Nothing else no pointer names is: PublishCAS writes a generation
// record before its pointer, so a candidate whose publication stopped between the
// two has a record too, and its Actions receipt may still publish it, even after
// a later generation of its key was published and removed. What a restart forgets
// waits for the full pass.
func (c *Client) inPressureLineage(records []cachePointer) bool {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()

	for i := range records {
		if _, ok := c.pressureLineage[lineageKey(records[i].Key, records[i].Generation)]; !ok {
			return false
		}
	}

	return len(records) > 0
}

// prunePressureLineage forgets each generation learnt pressureLineageKept ago.
func (c *Client) prunePressureLineage() {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()

	now := c.now()
	for key, at := range c.pressureLineage {
		if now.Sub(at) >= pressureLineageKept {
			delete(c.pressureLineage, key)
		}
	}
}

// evictGenerations is one round of a pass, under the cache lock, holding it for at
// most budget, what the pass has left of its own. evictSuperseded confines it to
// the superseded generations, without the index bookkeeping; evictPressure takes
// the generations a pointer names, and the lineage behind a pointer it removed,
// that nothing holds and went unused for olderThan, least recently used first,
// whatever their retention, and removes the pointers naming each it removes. Every
// mode removes a pointer whose generation is gone; only the full pass keeps the
// rest of the index tidy.
func (c *Client) evictGenerations(
	ctx context.Context, olderThan time.Duration, now time.Time, budget time.Duration,
	mode evictMode,
) evictionRound {
	// EVERY WRITER WAITS ON THIS LOCK, for at most cacheLockWaitLimit, and a
	// removal that fails no longer ends the pass, so the pass bounds how long it
	// holds the lock from the moment it has it and leaves the rest to the next.
	started := c.now()
	overBudget := func(what string) error {
		held := c.now().Sub(started)
		if held < budget {
			return nil
		}

		return fmt.Errorf("ceph: the cache lock was held %s, so %s wait for the next eviction pass",
			held.Round(time.Second), what)
	}

	var failures []error

	removed := 0
	done := func(stop error) evictionRound {
		return evictionRound{removed: removed, stop: stop, failures: failures}
	}

	metadata, err := c.cacheIndexMetadata(ctx)
	if err != nil {
		return done(err)
	}

	protected := map[string]bool{}
	retention := map[string]time.Duration{}
	generationMetadata := map[string][]string{}
	for key, value := range metadata {
		if !strings.HasPrefix(key, cacheMetaPrefix+"active.") {
			continue
		}

		var active cacheActive
		if json.Unmarshal([]byte(value), &active) != nil || !now.Before(active.Expires) {
			// THE BOOKKEEPING IS THE FULL PASS'S: an expired record protects nothing
			// either way, and removing it would spend the sweep's budget.
			if mode != evictExpired {
				continue
			}
			if err := overBudget("expired index records and every generation"); err != nil {
				return done(err)
			}
			if err := c.metaRemove(ctx, c.cacheIndex(), key); err != nil {
				return done(err)
			}

			continue
		}

		protected[active.Handle] = true
	}

	// current is the generation each key's pointer names, read before any expired
	// pointer is removed below: a generation older than an expired pointer's is
	// superseded all the same.
	current := map[string]string{}
	generationKeys := map[string][]string{}
	generationRecords := map[string][]cachePointer{}
	for key, value := range metadata {
		switch {
		case strings.HasPrefix(key, cacheMetaPrefix+"pointer."):
			var pointer cachePointer
			if json.Unmarshal([]byte(value), &pointer) == nil && pointer.Handle != "" && pointer.Key != "" {
				current[pointer.Key] = pointer.Handle
			}
		case strings.HasPrefix(key, cacheMetaPrefix+"generation."):
			var generation cachePointer
			if json.Unmarshal([]byte(value), &generation) == nil && generation.Handle != "" {
				generationKeys[generation.Handle] = append(generationKeys[generation.Handle], generation.Key)
				generationRecords[generation.Handle] = append(generationRecords[generation.Handle], generation)
			}
		}
	}

	// lastUsed is the latest use any record gives each generation, its pointer's
	// or its generation record's (a restore of a named generation refreshes the
	// latter alone), which pressure orders by; pointerKeys are the pointer records
	// naming each, which pressure removes with it, and pointers what they say.
	lastUsed := map[string]time.Time{}
	pointerKeys := map[string][]string{}
	pointers := map[string][]cachePointer{}

	for key, value := range metadata {
		switch {
		case strings.HasPrefix(key, cacheMetaPrefix+"pointer."):
			var pointer cachePointer
			if json.Unmarshal([]byte(value), &pointer) == nil && pointer.Handle != "" {
				age := retentionDuration(pointer, olderThan)
				retention[pointer.Handle] = age
				if pointer.UsedAt.After(lastUsed[pointer.Handle]) {
					lastUsed[pointer.Handle] = pointer.UsedAt
				}
				pointerKeys[pointer.Handle] = append(pointerKeys[pointer.Handle], key)
				pointers[pointer.Handle] = append(pointers[pointer.Handle], pointer)

				switch {
				case mode == evictPressure:
					// ONLY AN ACTIVE RECORD HOLDS A GENERATION UNDER PRESSURE: its
					// retention is what pressure overrides.
				case protected[pointer.Handle] || now.Sub(pointer.UsedAt) < age:
					protected[pointer.Handle] = true
				case mode == evictSuperseded:
					continue
				default:
					if err := overBudget("expired index records and every generation"); err != nil {
						return done(err)
					}
					if err := c.metaRemove(ctx, c.cacheIndex(), key); err != nil {
						return done(err)
					}
				}
			}
		case strings.HasPrefix(key, cacheMetaPrefix+"generation."):
			var generation cachePointer
			if json.Unmarshal([]byte(value), &generation) == nil && generation.Handle != "" {
				retention[generation.Handle] = retentionDuration(generation, olderThan)
				generationMetadata[generation.Handle] = append(generationMetadata[generation.Handle], key)
				if generation.UsedAt.After(lastUsed[generation.Handle]) {
					lastUsed[generation.Handle] = generation.UsedAt
				}
			}
		}
	}

	// SUPERSEDED ONLY ON A POSITIVE READING: every record naming the generation names
	// its key, and every such key's pointer names another generation. A generation
	// with no record, a record without a key or a key without a pointer is kept for
	// the full retention, whichever order the records are read in.
	superseded := func(handle string) bool {
		keys := generationKeys[handle]
		for _, key := range keys {
			newest, ok := current[key]
			if key == "" || !ok || newest == handle {
				return false
			}
		}

		return len(keys) > 0
	}

	images, err := c.cacheImages(ctx)
	if err != nil {
		return done(err)
	}
	present := make(map[string]bool, len(images))
	for _, name := range images {
		present[c.cfg.CachePool+"/"+name] = true
	}
	for handle, keys := range generationMetadata {
		if present[handle] || mode != evictExpired {
			continue
		}
		for _, key := range keys {
			if err := overBudget("expired index records and every generation"); err != nil {
				return done(err)
			}
			if err := c.metaRemove(ctx, c.cacheIndex(), key); err != nil {
				return done(err)
			}
		}
	}

	// A POINTER WHOSE GENERATION IS GONE GOES, in every round of every pass and
	// sweep, whatever the pool's fill: pressure removes a generation and then its
	// pointer, and a removal that failed between the two, or a process stopped
	// there, would otherwise leave Current and Match handing out a missing
	// generation and every save of the key refused, with no generation left to try
	// again from and pressure perhaps no longer running. The pointer was written
	// after its generation existed, and this round holds the lock every publication
	// takes, so an absent image is a removed one.
	for handle, keys := range pointerKeys {
		if present[handle] {
			continue
		}
		for _, key := range keys {
			if err := overBudget("pointers to removed generations and every generation"); err != nil {
				return done(err)
			}
			if err := c.metaRemove(ctx, c.cacheIndex(), key); err != nil {
				failures = append(failures, fmt.Errorf("ceph: remove the pointer to removed %s: %w", handle, err))
			}
		}
	}

	// UNRECORDED is a generation image no record of the index names: a candidate whose
	// publication has not recorded it yet, or never will (abandonedCandidate).
	//
	// AND NO TEXT OF THE INDEX NAMES IT, as DiscardCandidate reads it: a record that does
	// not decode still names what it names.
	//
	// READ WHOLE, AS ONE JSON OBJECT, never the plain listing the round's other reads
	// split by line: here an absence is a permission, and a listing cut short would be
	// one. A read that fails makes nothing unrecorded this round.
	var (
		indexText string
		indexRead bool
		indexErr  error
	)
	unrecorded := func(handle string) bool {
		if len(generationKeys[handle]) > 0 || len(pointerKeys[handle]) > 0 || protected[handle] {
			return false
		}

		if !indexRead {
			indexRead = true
			if indexText, indexErr = c.wholeCacheIndex(ctx); indexErr != nil {
				failures = append(failures, fmt.Errorf("ceph: no unrecorded candidate is judged this round: %w",
					indexErr))
			}
		}

		return indexErr == nil && !strings.Contains(indexText, strings.TrimPrefix(handle, c.cfg.CachePool+"/"))
	}

	generations := make([]string, 0, len(images))
	for _, name := range images {
		kind, named, ok := cacheImageName(name)
		if !ok || kind != "g" {
			continue
		}

		handle := c.cfg.CachePool + "/" + name
		switch mode {
		case evictExpired:
		case evictSuperseded:
			// AND AN ABANDONED CANDIDATE, which keeps every superseded generation of its
			// lineage behind it, so the sweep that takes those takes it first.
			// ITS AGE FIRST, which costs nothing, before the whole index is read.
			if !superseded(handle) && (now.Sub(named) < abandonedCandidateAge || !unrecorded(handle)) {
				continue
			}
		case evictPressure:
			// A KEY'S CURRENT GENERATION, OR ONE IN THE LINEAGE BEHIND A GENERATION
			// PRESSURE REMOVED, unused for olderThan and not deferred. The second is
			// how that lineage becomes the next candidate once the purge has deleted
			// the writer between them. NOT ANYTHING ELSE NO POINTER NAMES: PublishCAS
			// writes a generation record before its pointer, so a candidate whose
			// publication was interrupted has a record and no pointer too, and an
			// Actions receipt may still publish it; the full pass judges those by
			// their age.
			eligible := len(pointerKeys[handle]) > 0 || c.inPressureLineage(generationRecords[handle])
			if !eligible || now.Sub(lastUsed[handle]) < olderThan || c.pressureDeferredAt(handle) {
				continue
			}
		}

		generations = append(generations, name)
	}

	candidates := c.candidateJudge(images)

	var (
		order  []string
		cursor *string
	)

	if mode == evictPressure {
		// LEAST RECENTLY USED FIRST, so what a sweep's budget leaves is what jobs
		// read last, and the next sweep starts again from the oldest.
		order = slices.Clone(generations)
		slices.SortStableFunc(order, func(a, b string) int {
			return lastUsed[c.cfg.CachePool+"/"+a].Compare(lastUsed[c.cfg.CachePool+"/"+b])
		})
	} else {
		// A PASS CUT SHORT IS RESUMED WHERE IT STOPPED, so generations that fail
		// slowly at the front of the order cannot spend every pass's budget ahead of
		// the ones behind them. The sweep keeps a resume point of its own, so neither
		// moves the other's.
		cursor = &c.evictResume
		if mode == evictSuperseded {
			cursor = &c.sweepResume
		}

		c.evictMu.Lock()
		resume := *cursor
		c.evictMu.Unlock()

		first := 0
		if resume != "" {
			if i := slices.IndexFunc(generations, func(name string) bool { return name > resume }); i > 0 {
				first = i
			}
		}

		order = slices.Concat(generations[first:], generations[:first])
	}

	for i, name := range order {
		// WHY THE PASS STOPPED is never one of the failures the cap counts away.
		if err := ctx.Err(); err != nil {
			return done(err)
		}

		if err := overBudget(fmt.Sprintf("%d generation(s) from %s on", len(order)-i, name)); err != nil {
			if i > 0 && cursor != nil {
				c.evictMu.Lock()
				*cursor = order[i-1]
				c.evictMu.Unlock()
			}

			return done(err)
		}

		handle := c.cfg.CachePool + "/" + name
		if protected[handle] {
			continue
		}

		age := max(olderThan, retention[handle])
		switch {
		case mode == evictPressure:
			age = olderThan
		case superseded(handle):
			age = supersededGrace
		case unrecorded(handle):
			// A CANDIDATE THAT CANNOT BE JUDGED ABANDONED IS JUDGED AS BEFORE: the sweep
			// leaves it, and the full pass by the retention every unrecorded image had.
			// WITHIN WHAT THE ROUND HAS LEFT OF ITS BUDGET, so the cluster's clock's probes
			// cannot hold the lock past it, each under its own bound.
			judgeCtx, endJudgement := context.WithTimeout(ctx, max(budget-c.now().Sub(started), 0))
			abandoned, err := candidates.abandoned(judgeCtx, name, now)
			endJudgement()
			if err != nil {
				failures = append(failures, fmt.Errorf("ceph: judge unrecorded candidate %s: %w", handle, err))
			}

			// ITS JUDGEMENT ASKED RBD UNDER THE LOCK, whatever it answered, so the budget
			// is asked again before anything adds to it; and one that spent it is passed
			// over by the next pass, which reaches it again when its order comes round, so
			// a judgement slow every time cannot hold back every generation behind it.
			if err := overBudget(fmt.Sprintf("%d generation(s) after %s", len(order)-i-1, name)); err != nil {
				if cursor != nil {
					c.evictMu.Lock()
					*cursor = name
					c.evictMu.Unlock()
				}

				return done(err)
			}

			switch {
			case abandoned:
				age = abandonedCandidateAge
			case mode == evictSuperseded:
				continue
			}
		}

		gone, err := c.evictGeneration(ctx, name, handle, age, now, generationMetadata[handle])
		if err != nil {
			failures = append(failures, fmt.Errorf("ceph: evict expired generation %s: %w", handle, err))
		}

		if mode != evictPressure {
			if gone {
				removed++
			}

			continue
		}

		// ANYTHING PRESSURE TRIED AND DID NOT REMOVE WAITS ITS TURN once the sweep
		// ends: a failure, and also a generation a child still reads or one used
		// since, which answer no error, so none of them is first in every sweep's
		// order. Not before: a later round of the same sweep may take a generation
		// whose child the purge between rounds has just deleted.
		c.notePressureTried(handle, gone)
		if !gone {
			continue
		}

		removed++

		// THE POINTER GOES WITH IT. A pointer naming a removed generation would make
		// Current and Match hand it out, an Actions save of the key refuse as already
		// there, and a build cache's publication try to clone it, for the rest of the
		// key's retention. What its records name as the generation before it is
		// remembered as published, which makes the lineage behind it pressure's to
		// take as well, one generation at a time.
		c.notePressureLineage(slices.Concat(pointers[handle], generationRecords[handle]))
		for _, key := range pointerKeys[handle] {
			if err := c.metaRemove(ctx, c.cacheIndex(), key); err != nil {
				failures = append(failures, fmt.Errorf("ceph: remove the pointer to evicted %s: %w", handle, err))
			}
		}
	}

	if cursor != nil {
		c.evictMu.Lock()
		*cursor = ""
		c.evictMu.Unlock()
	}

	// A ROUND WHOSE LAST GENERATION SPENT THE BUDGET charges it to the pass, which
	// then runs no further round (Evict).
	return done(nil)
}

// evictGeneration removes one unprotected generation unused for age, keeping it
// on any answer it cannot read, and reports whether it removed the image.
func (c *Client) evictGeneration(
	ctx context.Context, name, handle string, age time.Duration, now time.Time, metadataKeys []string,
) (bool, error) {
	usedAt, ok := cacheTimeFromName(name)
	if value, found, err := c.metaGet(ctx, handle, cacheMetaPrefix+"used_at"); err != nil {
		return false, err
	} else if found {
		if parsed, parseErr := time.Parse(time.RFC3339Nano, value); parseErr == nil {
			usedAt, ok = parsed, true
		}
	}

	if !ok || now.Sub(usedAt) < age {
		return false, nil
	}

	mapped, err := c.mappedDevices(ctx, name)
	if err != nil {
		return false, err
	}

	if len(mapped) != 0 {
		return false, nil
	}

	if _, err := c.rbdCmd(ctx, false, noBlocklist("snap", "purge", handle)...); err != nil && !isNoSuchFile(err) {
		return false, fmt.Errorf("ceph: purge snapshots of expired cache %s: %w", handle, err)
	}

	if err := c.removeCacheImage(ctx, handle); err != nil {
		// A newer generation may still be a copy-on-write descendant. Keep this
		// generation's metadata so a later round can retry it once PurgeTrash has
		// deleted the retired writer between them.
		if isImageNotEmpty(err) {
			return false, nil
		}

		return false, err
	}

	for _, key := range metadataKeys {
		if err := c.metaRemove(ctx, c.cacheIndex(), key); err != nil {
			return true, err
		}
	}

	return true, nil
}

// evictionVolumeLimit bounds how many expired volumes one eviction pass moves to
// the trash, and so what one pass hands the purge. Eviction runs every six hours,
// so this clears a backlog of a few thousand within a day or two.
const evictionVolumeLimit = 1000

// evictionLockBudget bounds how long one eviction pass holds the cache lock,
// well inside cacheLockWaitLimit, the longest any writer waits for it.
const evictionLockBudget = 5 * time.Minute

// evictionFailuresReported bounds how many failures one eviction error names,
// because one cause, such as an unreadable cluster clock, fails every image alike.
const evictionFailuresReported = 10

// evictionFailures joins the first evictionFailuresReported failures and counts
// the rest.
type evictionFailures struct {
	named      []error
	unreported int
}

func (f *evictionFailures) add(err error) {
	if len(f.named) == evictionFailuresReported {
		f.unreported++

		return
	}

	f.named = append(f.named, err)
}

func (f *evictionFailures) err() error {
	if f.unreported == 0 {
		return errors.Join(f.named...)
	}

	return errors.Join(append(f.named, fmt.Errorf("ceph: and %d more eviction failure(s)",
		f.unreported))...)
}

// evictVolumes moves expired writable volumes to the trash on judgeVolumes'
// proof, outside the cache lock, and reports each volume it could not judge or
// whose move rbd did not confirm.
func (c *Client) evictVolumes(ctx context.Context, olderThan time.Duration) error {
	if c.sessions == nil {
		return errors.New("ceph: expired writable cache volumes are kept: this client was given no " +
			"way to read the node's cache sessions")
	}

	inSession, err := c.sessions()
	if err == nil && inSession == nil {
		err = errors.New("the reader returned none")
	}
	if err != nil {
		return fmt.Errorf("ceph: expired writable cache volumes are kept: could not tell which the "+
			"node's cache sessions hold: %w", err)
	}

	report, err := c.judgeVolumes(ctx, OrphanOptions{
		OlderThan: max(olderThan, OrphanMinimumAge), Limit: evictionVolumeLimit, Reclaim: true,
		InSession: inSession,
	})
	if err != nil {
		return fmt.Errorf("ceph: expired writable cache volumes are kept: %w", err)
	}

	var failures evictionFailures

	for _, image := range report.Images {
		if image.Verdict == OrphanUnknown || image.Verdict == OrphanMoveUnknown {
			failures.add(fmt.Errorf("ceph: expired cache volume %s/%s, %s: %w",
				c.cfg.CachePool, image.Name, image.Verdict, image.Err))
		}
	}

	return failures.err()
}

type cacheTrashImage struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// isTrashMovePending reports librbd refusing to remove a trash entry whose move
// into the trash never finished: EUCLEAN (117) from the `rbd trash rm` whose answer
// it reads (Ceph v20.2.0, librbd/api/Trash.cc Trash::remove). Seen on ubuntu-01 on
// 2026-11-09 for one cache volume moved on 2026-11-08, and on 2026-11-15 for one
// whose move timed out under a load of 60.
//
// THE ERRNO ALONE, NEVER ITS WORDS. rbd prints "rbd: error: image not fully moved
// to trash.", its progress line "Removing image: 0% complete...failed." and
// librbd's "image is pending moving to the trash." in whatever order its threads
// reach stderr, and the runner keeps only the last line (lastLine): on ubuntu-01 on
// 2026-11-15 that was the progress line, so a check for the words never matched and
// the entry was refused on every pass. Measured the same day against Ceph 20.2.0 in
// a container: 117 from that trash rm, with librbd's line last there. A 117 that
// meant something else finishes nothing either way: resumeTrashMove acts only on
// its own proof of the entry's name.
func isTrashMovePending(err error) bool {
	return exitedWith(err, 117)
}

// resumeTrashMove finishes an interrupted move of the image named name into the
// cache pool's trash, which librbd does when asked to move a name its directory
// no longer holds: it finds the trash entry of that name still marked moving and
// completes it (Ceph v20.2.0, librbd/api/Trash.cc Trash::move by name). Measured
// on ubuntu-01 (Ceph 20.2.0) on 2026-11-09 for the one entry stuck since
// 2026-11-08: `rbd info` of its name answered ENOENT, `rbd trash mv` of the name
// exited 0, and the purge's next `trash rm` of its id deleted it.
//
// ONLY FOR A WRITABLE CACHE VOLUME, AND ON PROOF ITS NAME IS GONE FROM THE POOL OR
// STILL NAMES THE ENTRY ITSELF. A move can be interrupted before or after it takes
// the name out of the directory, and `rbd trash mv` of the name finishes both:
// measured 2026-11-15 against Ceph 20.2.0, with moves killed partway, an entry
// whose name the directory no longer held and one whose name still resolved to the
// entry's own id were each finished by it and then deleted by `trash rm`, leaving
// no entry, no name and no data object. Asked of a name the directory holds for
// ANOTHER image, the same command would move that live image into the trash, so
// the name must resolve to the entry's id (idInTrash) or to nothing. A cache
// volume's name and an origin's (originName) carry a random suffix and are never
// made again, so neither proof is overtaken; a root disk's (billet-<lease>) is made
// again by a relaunch of its lease, which could land between the proof and the
// move, so one is reported and left for an operator. A reclaimed golden's
// (golden-<lease>) is finished like a cache volume's: the reclaim retired its name
// before the move (GoldenNameFree), so no golden is ever published under it again,
// and its builder's root disk must not be in the pool either. Anything else, a live
// image of another id or an answer that cannot tell, finishes nothing.
func (c *Client) resumeTrashMove(ctx context.Context, name, idInTrash string) error {
	if builder, _, golden := goldenBuilderOf(name); golden && goldenTrashName(name) {
		if err := c.goldenBuilderAbsent(ctx, builder); err != nil {
			return fmt.Errorf("ceph: the interrupted trash move of %s is not resumed: %w", bounded(name), err)
		}
	}

	if kind, _, ok := cacheImageName(name); !goldenTrashName(name) && (!ok || kind != "v") &&
		!originName.MatchString(name) {
		return fmt.Errorf("ceph: %s is not a cache volume, whose name is never made again, so its "+
			"interrupted trash move is left for an operator (`rbd trash mv` of the name, once nothing can "+
			"make it again)", bounded(name))
	}
	if err := checkCloneName(name); err != nil {
		return err
	}

	handle := c.cfg.CachePool + "/" + name
	out, err := c.rbdCmd(ctx, true, "info", handle)
	switch {
	case err == nil:
		var image struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(out, &image) != nil || image.ID == "" {
			return fmt.Errorf("ceph: could not tell which image %s names, so its interrupted trash move is "+
				"not resumed", handle)
		}
		if idInTrash == "" || image.ID != idInTrash {
			return fmt.Errorf("ceph: %s is still in the pool as another image, so its interrupted trash "+
				"move is not resumed", handle)
		}
	case !isNoSuchFile(err):
		return fmt.Errorf("ceph: could not tell whether %s is still in the pool, so its interrupted trash "+
			"move is not resumed: %w", handle, err)
	}

	if err := c.rbdCmdWithin(ctx, PurgeTimeout, noBlocklist("trash", "mv", handle)...); err != nil {
		return fmt.Errorf("ceph: finish the interrupted trash move of %s: %w", handle, err)
	}

	return nil
}

// isImageNotEmpty reports ENOTEMPTY (39): a copy-on-write child still reads the
// image. `rbd trash rm` prints different prose than `rbd rm`, so the errno is the
// stable part measured against both commands.
func isImageNotEmpty(err error) bool {
	return exitedWith(err, 39)
}

func retentionHours(key string) int {
	if strings.Contains(key, "/docker-images/") || strings.HasPrefix(key, "docker-images/") {
		return 8 * 24
	}

	return 7 * 24
}

func retentionDuration(pointer cachePointer, fallback time.Duration) time.Duration {
	if pointer.RetentionHours <= 0 {
		return fallback
	}

	return time.Duration(pointer.RetentionHours) * time.Hour
}

func (c *Client) cacheIndexMetadata(ctx context.Context) (map[string]string, error) {
	out, err := c.rbdCmd(ctx, false, "image-meta", "list", c.cacheIndex())
	if err != nil {
		// Strict: a list error must NOT be softened to an empty view. Evict reads
		// this same list to build its protected set, so an empty result on error
		// would let it sweep with an incomplete protected set and delete live
		// caches. Match, which reads this lock-free, tolerates a cold-index
		// ENOENT itself, close to its own miss.
		return nil, fmt.Errorf("ceph: list the cache index: %w", err)
	}

	metadata := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok {
			metadata[key] = strings.TrimSpace(value)
		}
	}

	return metadata, nil
}

// trashEntries lists the cache pool's trash, every entry named and identified: one this
// cannot read could be the image a caller looks for.
func (c *Client) trashEntries(ctx context.Context) ([]cacheTrashImage, error) {
	out, err := c.rbdCmd(ctx, true, "trash", "list", c.cfg.CachePool)
	if err != nil {
		return nil, fmt.Errorf("ceph: list the cache pool's trash: %w", err)
	}

	var entries []*cacheTrashImage
	if err := json.Unmarshal(out, &entries); err != nil || entries == nil ||
		slices.ContainsFunc(entries, func(e *cacheTrashImage) bool { return e == nil || e.Name == "" || e.ID == "" }) {
		return nil, fmt.Errorf("ceph: %s did not answer with a json trash list", c.bin)
	}

	listed := make([]cacheTrashImage, 0, len(entries))
	for _, e := range entries {
		listed = append(listed, *e)
	}

	return listed, nil
}

func (c *Client) cacheImages(ctx context.Context) ([]string, error) {
	out, err := c.rbdCmd(ctx, true, "-p", c.cfg.CachePool, "ls")
	if err != nil {
		return nil, fmt.Errorf("ceph: list cache images: %w", err)
	}

	var names []*string
	if err := json.Unmarshal(out, &names); err != nil || names == nil ||
		slices.ContainsFunc(names, func(n *string) bool { return n == nil || *n == "" }) {
		return nil, fmt.Errorf("ceph: %s did not answer with a json cache image list", c.bin)
	}

	listed := make([]string, 0, len(names))
	for _, n := range names {
		listed = append(listed, *n)
	}

	slices.Sort(listed)

	return listed, nil
}

func cacheTimeFromName(name string) (time.Time, bool) {
	parts := strings.Split(name, "-")
	if len(parts) < 4 {
		return time.Time{}, false
	}

	seconds, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return time.Time{}, false
	}

	return time.Unix(seconds, 0).UTC(), true
}

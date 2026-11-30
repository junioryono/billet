package ceph

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"
)

// A golden's files are shared beside its disk, as two images in the cache pool:
// GoldenPrefix+builder+goldenStateSuffix and +goldenMemorySuffix. Each records its
// exact size and the deployment that shared it, and the state's records the golden's
// compatibility record. The record is written last, so a share interrupted anywhere
// before it is a share that is not there (SharedGolden).
const (
	goldenSizeKey   = goldenMetaPrefix + "size"
	goldenRecordKey = goldenMetaPrefix + "record"
	// maxSharedRecord bounds the compatibility record a share carries, which is a few
	// hundred bytes.
	maxSharedRecord = 64 << 10
)

// ShareTimeout bounds copying one of a golden's files into or out of the cluster:
// a memory file is the guest's whole memory, and measured on the reference node
// (2026-11-30) 64 MiB took 0.52 s in and 0.14 s out, so a 64 GiB guest is minutes.
const ShareTimeout = 30 * time.Minute

// ShareGoldenFiles copies a golden's published state and memory into the cache pool
// beside its disk, with its compatibility record, so another node of this cluster can
// fetch it (FetchGoldenFiles). deployment is the deployment sharing it, which a
// reclaim is scoped by.
//
// ONLY A GOLDEN deployment PUBLISHED: the disk beside which the files go must record
// deployment, so a share can neither attach files to another deployment's golden nor
// replace files another deployment shared, which are refused as they are.
//
// THE MEMORY FIRST AND THE STATE'S RECORD LAST, so the record is the last thing a
// share writes: a share interrupted anywhere before it is one SharedGolden finds
// unfinished. IDEMPOTENT: a file already shared whole, at the size given and with this
// record, is left as it is, and one of this deployment's shared partially, or with
// another size or record, is removed and shared again.
//
// FROM THE CALLER'S OPEN FILES, never a path: `rbd import - <image>` reads its
// standard input, so what is shared is the inode the caller judged, whatever the name
// holds by now, and exactly size bytes of it. rbd creates the image, refusing (exit 17,
// measured 2026-11-30) one that already exists. Measured the same day: an import from
// standard input keeps the exact size, 70,001 bytes included, and an export writes
// exactly it.
func (c *Client) ShareGoldenFiles(
	ctx context.Context, builder, deployment string, state io.Reader, stateSize int64, memory io.Reader,
	memorySize int64, record []byte,
) error {
	if !isLeaseID(builder) {
		return fmt.Errorf("ceph: %s does not name a golden's builder", bounded(builder))
	}

	if err := checkGoldenMeta(map[string]string{"deployment": deployment, "builder": builder}); err != nil {
		return err
	}

	if len(record) == 0 || len(record) > maxSharedRecord {
		return fmt.Errorf("ceph: a golden's record is %d bytes, and a shared one is 1 to %d", len(record),
			maxSharedRecord)
	}

	// ONE SHARE AT A TIME, ACROSS EVERY NODE OF THE CLUSTER: a share reads what is
	// there and then replaces what is not whole, and two at once could each take the
	// other's finished image for an unfinished one.
	return c.withShareLock(ctx, func() error {
		return c.shareLocked(ctx, builder, deployment, state, stateSize, memory, memorySize, record)
	})
}

// withShareLock runs fn holding the cache pool's share lock, and lets it go after on a
// context of its own, joining a failed release to fn's error.
func (c *Client) withShareLock(ctx context.Context, fn func() error) error {
	lock, err := c.takeShareLock(ctx)
	if err != nil {
		return err
	}

	fnErr := fn()

	if releaseErr := c.releaseGoldenLock(ctx, lock); releaseErr != nil {
		return errors.Join(fnErr, fmt.Errorf("ceph: release the share lock of %s: %w", c.cfg.CachePool,
			releaseErr))
	}

	return fnErr
}

// shareLocked is ShareGoldenFiles under the share lock.
func (c *Client) shareLocked(
	ctx context.Context, builder, deployment string, state io.Reader, stateSize int64, memory io.Reader,
	memorySize int64, record []byte,
) error {
	disk := c.cfg.CachePool + "/" + GoldenPrefix + builder

	meta, err := c.goldenMeta(ctx, disk)
	if err != nil {
		return fmt.Errorf("ceph: share the files of %s: %w", disk, err)
	}

	if meta["deployment"] != deployment {
		return fmt.Errorf("ceph: %s records deployment %s, not %s, so its files are not shared beside it",
			disk, bounded(meta["deployment"]), bounded(deployment))
	}

	encoded := base64.StdEncoding.EncodeToString(record)

	for _, f := range []struct {
		r      io.Reader
		size   int64
		suffix string
		record bool
	}{
		{memory, memorySize, goldenMemorySuffix, false},
		{state, stateSize, goldenStateSuffix, true},
	} {
		if f.r == nil || f.size <= 0 {
			return fmt.Errorf("ceph: the golden's %s is not a file to share", f.suffix)
		}

		image := c.cfg.CachePool + "/" + GoldenPrefix + builder + f.suffix

		want := map[string]string{goldenSizeKey: strconv.FormatInt(f.size, 10),
			goldenMetaPrefix + "deployment": deployment}
		if f.record {
			want[goldenRecordKey] = encoded
		}

		if err := c.shareOne(ctx, image, f.r, f.size, deployment, want); err != nil {
			return err
		}
	}

	return nil
}

// goldenShareLockName is the image whose advisory lock every share in a cache pool
// takes. Not golden-<lease id>, so no listing or reclaim of goldens takes it for one,
// and no name a sweep of cache volumes knows. It stays for good, as the cache index's
// lock image does.
const goldenShareLockName = GoldenPrefix + "share-lock"

// shareLockRetry is how soon a share waiting for another first asks again, doubling
// to shareLockRetryMax: a wait can last a whole share, and every ask is two rbd
// processes.
const (
	shareLockRetry    = time.Second
	shareLockRetryMax = 15 * time.Second
)

// shareLockStaleAfter is how old a silent share lock must be before it is broken: past
// the longest a live holder runs, a share's two removals and two imports (PurgeTimeout
// and ShareTimeout each) or a reclaim's removals and trash move, with room for their
// labels and snapshots. Not StaleLockAfter, which waits out a build script that writes
// no heartbeat; every holder of this lock beats, so a dead one costs at most this long.
const shareLockStaleAfter = 2*(ShareTimeout+PurgeTimeout) + 10*time.Minute

// takeShareLock takes the cache pool's share lock, waiting for a share that holds it
// until ctx ends. A holder that died is found stale and its lock broken by the lock's
// own rules (takeLock, shareLockStaleAfter and the heartbeat).
func (c *Client) takeShareLock(ctx context.Context) (*PublishLock, error) {
	return c.takeGoldenLock(ctx, c.cfg.CachePool+"/"+goldenShareLockName, shareLockStaleAfter, shareLockRetry,
		shareLockRetryMax, nil)
}

// releaseGoldenLock lets lock go, trying undoAttempts times on a context of its own
// before it gives the cookie up: one left behind holds every waiter until the stale
// bound, and for the generation lock a capture's guest waits paused through it.
//
// A RETRY THAT FINDS ITS COOKIE GONE AFTER AN EARLIER ATTEMPT SENT `lock rm` WAS
// RELEASED: that removal landed and only its answer was lost. Gone without one means
// the lock was broken from under its holder.
func (c *Client) releaseGoldenLock(ctx context.Context, lock *PublishLock) error {
	ctx = context.WithoutCancel(ctx)

	var err error

	for attempt := range undoAttempts {
		if attempt > 0 {
			c.undoPause(ctx, c.undoBackoff<<(attempt-1))
		}

		releaseCtx, cancel := context.WithTimeout(ctx, c.wait)
		err = lock.Release(releaseCtx)

		cancel()

		switch {
		case err == nil:
			return nil
		// GONE AFTER A REMOVAL THIS SENT is that removal, landed; gone otherwise, as
		// after a listing that failed before any removal, is a lock broken from under it.
		case errors.Is(err, errLockNotHeld) && lock.removalSent:
			return nil
		case errors.Is(err, errLockNotHeld):
			return err
		}
	}

	return fmt.Errorf("after %d attempts: %w", undoAttempts, err)
}

// takeGoldenLock takes the advisory lock on image, a pool/name spec, waiting for a
// holder until ctx ends and breaking one silent past staleAfter (takeLock); it asks
// again after retry, doubling to retryMax.
//
// beforeAttempt, when given, runs before every attempt.
func (c *Client) takeGoldenLock(
	ctx context.Context, image string, staleAfter, retry, retryMax time.Duration,
	beforeAttempt func(context.Context),
) (*PublishLock, error) {
	for {
		if beforeAttempt != nil {
			beforeAttempt(ctx)
		}

		cookie, err := publishCookie(c.now())
		if err != nil {
			return nil, err
		}

		lock, err := c.takeLock(ctx, image, cookie, c.now(), staleAfter)
		if err == nil {
			return lock, nil
		}

		if !errors.Is(err, errLockContended) {
			return nil, fmt.Errorf("ceph: take the lock %s: %w", image, err)
		}

		wait := time.NewTimer(retry)
		retry = min(2*retry, retryMax)

		select {
		case <-ctx.Done():
			wait.Stop()

			return nil, fmt.Errorf("ceph: wait for the lock %s: %w", image, ctx.Err())
		case <-wait.C:
		}
	}
}

// shareOne makes image a whole copy of path carrying want, the record key last. An
// image another deployment's label names is refused, never replaced.
func (c *Client) shareOne(
	ctx context.Context, image string, r io.Reader, size int64, deployment string, want map[string]string,
) error {
	have, err := c.rawMeta(ctx, image)

	switch {
	case err == nil && sameMeta(have, want):
		return nil
	case err == nil && have[goldenMetaPrefix+"deployment"] != "" &&
		have[goldenMetaPrefix+"deployment"] != deployment:
		return fmt.Errorf("ceph: %s was shared by deployment %s, and is not replaced by %s", image,
			bounded(have[goldenMetaPrefix+"deployment"]), bounded(deployment))
	case err == nil:
		// THIS DEPLOYMENT'S, OR UNLABELLED BESIDE A DISK PROVED THIS DEPLOYMENT'S, and
		// not whole: removed and shared again.
		if err := c.removeShared(ctx, image); err != nil {
			return err
		}
	case !errors.Is(err, ErrNoSuchGolden):
		return err
	default:
		// A NAME NOTHING CAN OPEN MAY BE A REMOVAL CUT SHORT, whose data stays and whose
		// name an import cannot take (measured on root clones, 2026-09-29, #280); `rbd
		// rm` finishes one and answers ENOENT for none. Safe under the share lock, the
		// only thing that creates these names, so none is an import still starting.
		if err := c.removeShared(ctx, image); err != nil {
			return err
		}
	}

	// EXACTLY size BYTES: no more is read, and fewer is a share that is not whole,
	// removed again so nothing reads it as one.
	in := &countingReader{r: io.LimitReader(r, size)}

	if err := c.streamWithin(ctx, ShareTimeout, in, nil, "import", "--image-feature", cacheImageFeatures, "-",
		image); err != nil {
		return fmt.Errorf("ceph: share %s as client.%s: %w", image, c.cfg.User, err)
	}

	if in.read != size {
		return errors.Join(fmt.Errorf("ceph: %s was shared from %d bytes of the %d given", image, in.read, size),
			c.removeShared(ctx, image))
	}

	for _, key := range []string{goldenSizeKey, goldenMetaPrefix + "deployment", goldenRecordKey} {
		value, ok := want[key]
		if !ok {
			continue
		}

		if _, err := c.rbdCmd(ctx, false, "image-meta", "set", image, key, value); err != nil {
			return fmt.Errorf("ceph: record what %s holds as client.%s: %w", image, c.cfg.User, err)
		}
	}

	return nil
}

// sameMeta reports whether have carries every key of want with its value.
func sameMeta(have, want map[string]string) bool {
	for key, value := range want {
		if have[key] != value {
			return false
		}
	}

	return true
}

// rawMeta reads every metadata key an image carries, ErrNoSuchGolden for no image.
func (c *Client) rawMeta(ctx context.Context, image string) (map[string]string, error) {
	out, err := c.rbdCmd(ctx, true, "image-meta", "list", image)
	if err != nil {
		if isNoSuchFile(err) {
			return nil, fmt.Errorf("%w: %s", ErrNoSuchGolden, image)
		}

		return nil, fmt.Errorf("ceph: read what %s holds: %w", image, err)
	}

	meta := map[string]string{}
	if len(trimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &meta); err != nil || meta == nil {
			return nil, fmt.Errorf("ceph: %s did not answer with the metadata of %s as a json object", c.bin,
				image)
		}
	}

	return meta, nil
}

// SharedGolden reads what a share of builder's golden holds, before anything is
// copied: the compatibility record, the deployment that shared it, and the exact size
// of the state and the memory, each as recorded and as the cluster sizes the image.
//
// A SHARE THAT IS NOT WHOLE IS NOT THERE (ErrNoSuchGolden): a missing image, a missing
// record, or an image whose size is not the size recorded for it.
func (c *Client) SharedGolden(ctx context.Context, builder string) ([]byte, string, int64, int64, error) {
	var (
		record     []byte
		deployment string
	)

	if !isLeaseID(builder) {
		return nil, "", 0, 0, fmt.Errorf("ceph: %s does not name a golden's builder", bounded(builder))
	}

	sizes := make([]int64, 2)

	for i, suffix := range []string{goldenStateSuffix, goldenMemorySuffix} {
		image := c.cfg.CachePool + "/" + GoldenPrefix + builder + suffix

		meta, err := c.rawMeta(ctx, image)
		if err != nil {
			return nil, "", 0, 0, err
		}

		recorded, err := strconv.ParseInt(meta[goldenSizeKey], 10, 64)
		if err != nil || recorded <= 0 {
			return nil, "", 0, 0, fmt.Errorf("%w: %s records no size, so its share never finished",
				ErrNoSuchGolden, image)
		}

		actual, err := c.imageSize(ctx, image)
		if err != nil {
			return nil, "", 0, 0, err
		}

		if actual != recorded {
			return nil, "", 0, 0, fmt.Errorf("%w: %s is %d bytes and records %d", ErrNoSuchGolden, image,
				actual, recorded)
		}

		sizes[i] = recorded

		owner := meta[goldenMetaPrefix+"deployment"]
		if i == 0 {
			deployment = owner

			encoded, ok := meta[goldenRecordKey]
			if !ok {
				return nil, "", 0, 0, fmt.Errorf("%w: %s records no compatibility record, so its share "+
					"never finished", ErrNoSuchGolden, image)
			}

			if record, err = base64.StdEncoding.DecodeString(encoded); err != nil || len(record) == 0 ||
				len(record) > maxSharedRecord {
				return nil, "", 0, 0, fmt.Errorf("ceph: %s records a compatibility record that is not one",
					image)
			}
		} else if owner != deployment {
			return nil, "", 0, 0, fmt.Errorf("ceph: the shared files of %s%s name deployments %s and %s",
				GoldenPrefix, builder, bounded(deployment), bounded(owner))
		}
	}

	return record, deployment, sizes[0], sizes[1], nil
}

// imageSize is an image's size in bytes, as the cluster reports it.
func (c *Client) imageSize(ctx context.Context, image string) (int64, error) {
	out, err := c.rbdCmd(ctx, true, "info", image)
	if err != nil {
		if isNoSuchFile(err) {
			return 0, fmt.Errorf("%w: %s", ErrNoSuchGolden, image)
		}

		return 0, fmt.Errorf("ceph: read the size of %s: %w", image, err)
	}

	var info struct {
		Size int64 `json:"size"`
	}
	if err := json.Unmarshal(out, &info); err != nil || info.Size <= 0 {
		return 0, fmt.Errorf("ceph: %s did not answer with the size of %s", c.bin, image)
	}

	return info.Size, nil
}

// FetchGoldenFiles copies the shared state and memory of builder's golden to state
// and memory, at most stateSize and memorySize bytes each, and exactly that many.
//
// THE BOUND IS ENFORCED AS IT IS COPIED (`rbd export <image> -` through a capped
// writer), never only checked afterwards: the sizes were read before the copy, and an
// image resized or replaced since would otherwise fill the node's disk before anything
// refused it. Nothing here is trusted beyond that: the caller digests what arrived.
func (c *Client) FetchGoldenFiles(
	ctx context.Context, builder string, state, memory io.Writer, stateSize, memorySize int64,
) error {
	if !isLeaseID(builder) {
		return fmt.Errorf("ceph: %s does not name a golden's builder", bounded(builder))
	}

	for _, f := range []struct {
		suffix string
		w      io.Writer
		size   int64
	}{
		{goldenStateSuffix, state, stateSize},
		{goldenMemorySuffix, memory, memorySize},
	} {
		if f.size <= 0 {
			return fmt.Errorf("ceph: a fetch of %s%s%s was given no size to hold it to", GoldenPrefix, builder,
				f.suffix)
		}

		image := c.cfg.CachePool + "/" + GoldenPrefix + builder + f.suffix
		capped := &cappedWriter{w: f.w, left: f.size}

		err := c.streamWithin(ctx, ShareTimeout, nil, capped, "export", image, "-")

		// THE WRITER'S REFUSAL FIRST: rbd reports only the pipe it found closed.
		if capped.refused {
			return fmt.Errorf("ceph: %s is larger than the %d bytes its share recorded: %w", image, f.size,
				errOverBound)
		}

		if err != nil {
			switch {
			case isNoSuchFile(err):
				return fmt.Errorf("%w: %s could not be fetched: %w", ErrNoSuchGolden, image, err)
			default:
				return fmt.Errorf("ceph: fetch %s as client.%s: %w", image, c.cfg.User, err)
			}
		}

		if capped.written != f.size {
			return fmt.Errorf("ceph: %s gave %d bytes, and its share recorded %d", image, capped.written, f.size)
		}
	}

	return nil
}

// removeSharedGolden removes a golden's shared files on a reclaim's behalf: only a
// file that records deployment, or records none when the reclaim proved the disk was
// deployment's (diskProved), because a share interrupted before its metadata was
// written records nothing and is still this golden's.
func (c *Client) removeSharedGolden(ctx context.Context, builder, deployment string, diskProved bool) error {
	for _, suffix := range []string{goldenStateSuffix, goldenMemorySuffix} {
		image := c.cfg.CachePool + "/" + GoldenPrefix + builder + suffix

		meta, err := c.rawMeta(ctx, image)

		// ONE NOTHING CAN OPEN, beside a disk that proves the golden ours, is finished
		// too, in case a removal was cut short (shareOne): left, it would outlive the
		// disk, and nothing could prove it ours again. Without that proof it is left.
		if errors.Is(err, ErrNoSuchGolden) {
			if diskProved {
				if err := c.removeShared(ctx, image); err != nil {
					return err
				}

				continue
			}

			// WITHOUT THE DISK'S PROOF, one that will not open is gone only as the pool's
			// listing says; one still listed is left, its owner unread.
			if gone, err := c.goldenGone(ctx, image); !gone {
				return err
			}

			continue
		}

		if err != nil {
			return fmt.Errorf("ceph: reclaim %s: %w", image, err)
		}

		owner := meta[goldenMetaPrefix+"deployment"]

		switch {
		case owner == deployment:
		case owner == "" && diskProved:
		case owner == "":
			return fmt.Errorf("ceph: %s records no deployment, and the golden's disk that would prove it %s's "+
				"is gone, so it is left for an operator", image, bounded(deployment))
		default:
			return fmt.Errorf("ceph: %s was shared by deployment %s, not %s, and is not reclaimed", image,
				bounded(owner), bounded(deployment))
		}

		if err := c.removeShared(ctx, image); err != nil {
			return err
		}
	}

	return nil
}

// removeShared removes one shared file's image, an absent one being success. Never a
// clone's parent, so `rbd rm` and not the trash.
func (c *Client) removeShared(ctx context.Context, image string) error {
	if err := c.rbdCmdWithin(ctx, PurgeTimeout, "rm", image); err != nil && !isNoSuchFile(err) {
		return fmt.Errorf("ceph: remove %s as client.%s: %w", image, c.cfg.User, err)
	}

	return nil
}

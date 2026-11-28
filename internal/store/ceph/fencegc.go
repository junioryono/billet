package ceph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// fenceCounterKey is the newest fence any key's record held when the collector
// removed it. A key with no fence record of its own is issued the next fence after
// it, so a key whose record was collected never goes back (AcquireWriter promises
// a monotonically newer fence).
const fenceCounterKey = cacheMetaPrefix + "fence"

const (
	// fenceCollectBatch is how many fence records one hold of the cache lock
	// removes: each is an `rbd image-meta remove`, about 60 ms on the reference
	// node (2026-11-28), so a batch holds a writer back by a few seconds at most.
	fenceCollectBatch = 50
	// fenceCollectBudget bounds one full eviction pass's collection, the lock
	// released between batches. About 3,000 a pass, every six hours, cleared the
	// reference node's 21,912 in about two days.
	fenceCollectBudget = 5 * time.Minute
	// fenceBatchHoldMax bounds one batch's hold of the lock whatever its removals
	// take, far inside cacheLockWaitLimit, the longest a writer waits for it.
	fenceBatchHoldMax = 30 * time.Second
)

// issuedFence is the newest fence key may have been issued: the higher of its own
// record and the counter the collector raised before removing records.
//
// THE COUNTER ALWAYS, NOT ONLY FOR A KEY WITH NO RECORD. A node of an earlier
// release reads a collected key's missing record as zero and writes it again at
// fence 1, and a record preferred over the counter would carry every later writer
// of that key on from there.
func (c *Client) issuedFence(ctx context.Context, key string) (uint64, error) {
	counter, err := c.fenceCounter(ctx)
	if err != nil {
		return 0, err
	}

	value, ok, err := c.metaGet(ctx, c.cacheIndex(), fenceKey(key))
	if err != nil || !ok {
		return counter, err
	}

	fence, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("ceph: cache %q has an invalid fencing token", key)
	}

	return max(fence, counter), nil
}

// fenceCounter reads fenceCounterKey; an absent counter is zero, since nothing has
// been collected.
func (c *Client) fenceCounter(ctx context.Context) (uint64, error) {
	value, ok, err := c.metaGet(ctx, c.cacheIndex(), fenceCounterKey)
	if err != nil || !ok {
		return 0, err
	}

	counter, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, errors.New("ceph: the cache index's fence counter is not a number")
	}

	return counter, nil
}

// CollectFences removes the fence records of keys the index no longer names
// otherwise, in batches under the cache lock, and reports how many it removed.
//
// A KEY'S FENCE RECORD WAS NEVER REMOVED: on the reference node on 2026-11-28 the
// index held 21,912 of them among 28,054 records, every key ever written, and
// Match on a miss and every eviction round list the whole index (#944).
//
// ONLY A KEY NOTHING ELSE NAMES, no pointer, writer or generation record, so a
// node of an earlier release, which reads a missing record as fence zero, finds
// one for every key it can still publish to. And the counter is raised to every
// fence a batch removes BEFORE the first removal, so a batch cut short leaves the
// counter covering whatever it removed.
func (c *Client) CollectFences(ctx context.Context) (int, error) {
	return c.collectFences(ctx, fenceCollectBudget, cacheLockRetryDelay)
}

func (c *Client) collectFences(ctx context.Context, budget, retry time.Duration) (int, error) {
	// ASKED WITHOUT THE LOCK FIRST, so a pass with nothing to collect never takes
	// it; each batch reads the index again under it.
	metadata, err := c.cacheIndexMetadata(ctx)
	if err != nil {
		return 0, err
	}

	if len(collectableFences(metadata)) == 0 {
		return 0, nil
	}

	started := c.now()
	removed := 0

	for c.now().Sub(started) < budget {
		// THE LOCK LEFT FREE BEFORE EVERY BATCH, the first included, because the
		// eviction round before it has only just released it.
		if !sleepFor(ctx, evictionRoundGap(retry)) {
			return removed, ctx.Err()
		}

		var (
			batch int
			more  bool
		)

		err := c.withCacheLock(ctx, c.now(), func(time.Time) error {
			var err error
			batch, more, err = c.collectFenceBatch(ctx)

			return err
		})

		removed += batch
		if err != nil {
			return removed, err
		}

		if !more {
			return removed, nil
		}
	}

	return removed, nil
}

// fenceRecord is a key's fence record and the fence it holds.
type fenceRecord struct {
	key   string
	fence uint64
}

// collectableFences are the fence records of keys no pointer, writer or
// generation record names, in key order.
func collectableFences(metadata map[string]string) []fenceRecord {
	named := map[string]bool{}

	for key := range metadata {
		for _, kind := range []string{"pointer.", "writer.", "generation."} {
			rest, ok := strings.CutPrefix(key, cacheMetaPrefix+kind)
			if !ok {
				continue
			}

			digest, _, _ := strings.Cut(rest, ".")
			named[digest] = true
		}
	}

	var collectable []fenceRecord

	for key, value := range metadata {
		digest, ok := strings.CutPrefix(key, cacheMetaPrefix+"fence.")
		if !ok || digest == "" || named[digest] {
			continue
		}

		// AN UNREADABLE RECORD IS KEPT: AcquireWriter refuses its key either way,
		// and the counter cannot cover a value it cannot read.
		fence, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			continue
		}

		collectable = append(collectable, fenceRecord{key: key, fence: fence})
	}

	slices.SortFunc(collectable, func(a, b fenceRecord) int { return strings.Compare(a.key, b.key) })

	return collectable
}

// collectFenceBatch removes up to fenceCollectBatch fence records nothing else in
// the index names, under the cache lock its caller holds, for at most
// fenceBatchHoldMax, and reports whether any it could collect is left.
func (c *Client) collectFenceBatch(ctx context.Context) (int, bool, error) {
	held := c.now()

	metadata, err := c.cacheIndexMetadata(ctx)
	if err != nil {
		return 0, false, err
	}

	all := collectableFences(metadata)
	collectable := all[:min(len(all), fenceCollectBatch)]

	if len(collectable) == 0 {
		return 0, false, nil
	}

	counter := uint64(0)
	if value, ok := metadata[fenceCounterKey]; ok {
		counter, err = strconv.ParseUint(value, 10, 64)
		if err != nil {
			return 0, false, errors.New("ceph: the cache index's fence counter is not a number")
		}
	}

	highest := counter
	for _, r := range collectable {
		highest = max(highest, r.fence)
	}

	if highest > counter {
		if err := c.metaSet(ctx, c.cacheIndex(), fenceCounterKey, strconv.FormatUint(highest, 10)); err != nil {
			return 0, false, err
		}
	}

	removed := 0

	for _, r := range collectable {
		// BEFORE EACH REMOVAL, so one slow command cannot carry a batch past what a
		// waiting writer is willing to wait.
		if c.now().Sub(held) >= fenceBatchHoldMax {
			return removed, true, nil
		}

		if err := c.metaRemove(ctx, c.cacheIndex(), r.key); err != nil {
			return removed, true, fmt.Errorf("ceph: remove the fence record of a key nothing names: %w", err)
		}

		removed++
	}

	return removed, len(all) > removed, nil
}

package ceph

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A KEY'S FENCE RECORD IS COLLECTED ONLY WHEN NOTHING ELSE NAMES THE KEY, the
// counter first covering what is removed, and the removals made under the lock.
func TestOnlyAFenceNothingElseNamesIsCollected(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	index := c.cacheIndex()
	f.metadata[index] = map[string]string{
		fenceKey("gone-a"):                "7",
		fenceKey("gone-b"):                "12",
		fenceKey("pointed"):               "30",
		fenceKey("writing"):               "40",
		fenceKey("generated"):             "50",
		fenceKey("unreadable"):            "not-a-number",
		pointerKey("pointed"):             `{"key":"pointed"}`,
		writerKey("writing"):              `{"holder":"node"}`,
		generationKey("generated", "g-1"): `{"key":"generated"}`,
		fenceCounterKey:                   "9",
	}

	n, err := c.collectFences(t.Context(), time.Minute, time.Millisecond)
	if err != nil || n != 2 {
		t.Fatalf("collectFences = %d, %v, want the two keys nothing names", n, err)
	}

	meta := f.metadata[index]
	for _, key := range []string{"gone-a", "gone-b"} {
		if _, ok := meta[fenceKey(key)]; ok {
			t.Errorf("the fence of %s, which nothing names, was kept", key)
		}

		if !f.removeLocked[fenceKey(key)] {
			t.Errorf("the fence of %s was removed without the cache lock", key)
		}
	}

	for _, key := range []string{"pointed", "writing", "generated", "unreadable"} {
		if _, ok := meta[fenceKey(key)]; !ok {
			t.Errorf("the fence of %s was collected", key)
		}
	}

	if got := meta[fenceCounterKey]; got != "12" {
		t.Errorf("the counter is %q after collecting fences 7 and 12 over 9, want 12", got)
	}
}

// AND THE KEY'S NEXT WRITER IS ISSUED A NEWER FENCE THAN ANY IT HAD.
func TestACollectedKeysNextFenceIsNewer(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	f.metadata[c.cacheIndex()] = map[string]string{fenceKey("old-key"): "41"}

	if n, err := c.collectFences(t.Context(), time.Minute, time.Millisecond); err != nil || n != 1 {
		t.Fatalf("collectFences = %d, %v", n, err)
	}

	_, fence, err := c.AcquireWriter(t.Context(), "old-key", "node-a", time.Minute)
	if err != nil {
		t.Fatalf("AcquireWriter: %v", err)
	}

	if fence != 42 {
		t.Errorf("a collected key at fence 41 was issued %d, want 42", fence)
	}
}

// THE COUNTER COVERS A BATCH BEFORE ITS FIRST REMOVAL, so a batch cut short
// after removing some records has already carried every key it removed forward.
func TestTheCounterCoversABatchBeforeItsFirstRemoval(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	index := c.cacheIndex()
	f.metadata[index] = map[string]string{fenceKey("a"): "5", fenceKey("b"): "8", fenceKey("c"): "3"}

	var seen []string

	// FENCE RECORDS ONLY: the lock's release removes its heartbeat from the index too.
	f.onMetaRemove = func(key string) error {
		if !strings.HasPrefix(key, cacheMetaPrefix+"fence.") {
			return nil
		}

		seen = append(seen, f.metadata[index][fenceCounterKey])
		if len(seen) == 2 {
			return errors.New("injected metadata removal failure")
		}

		return nil
	}

	n, err := c.collectFences(t.Context(), time.Minute, time.Millisecond)
	if err == nil || n != 1 {
		t.Fatalf("collectFences = %d, %v, want one record removed and the second removal reported", n, err)
	}

	if len(seen) != 2 || seen[0] != "8" || seen[1] != "8" {
		t.Errorf("the counter read %v at the batch's removals, want 8 from the first", seen)
	}
}

// A NODE OF AN EARLIER RELEASE WRITES A COLLECTED KEY'S RECORD AGAIN FROM ZERO,
// and the key's next writer on this release still goes past the counter.
func TestARecordAnEarlierReleaseWroteAgainDoesNotCarryTheFenceBack(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	f.metadata[c.cacheIndex()] = map[string]string{
		fenceCounterKey: "41",
		fenceKey("key"): "1",
	}

	_, fence, err := c.AcquireWriter(t.Context(), "key", "node-a", time.Minute)
	if err != nil {
		t.Fatalf("AcquireWriter: %v", err)
	}

	if fence != 42 {
		t.Errorf("a key at record 1 under counter 41 was issued %d, want 42", fence)
	}
}

// ONE BATCH HOLDS THE LOCK FOR AT MOST fenceBatchHoldMax, however slow its
// removals, and the rest go in the next.
func TestABatchStopsAtItsHoldOfTheLock(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	index := c.cacheIndex()
	f.metadata[index] = map[string]string{}

	for i := range 5 {
		f.metadata[index][fenceKey(fmt.Sprintf("slow-%d", i))] = strconv.Itoa(i + 1)
	}

	clock := time.Now()
	c.clock = func() time.Time { return clock }

	f.onMetaRemove = func(string) error {
		clock = clock.Add(fenceBatchHoldMax * 2 / 3)

		return nil
	}

	n, err := c.collectFences(t.Context(), time.Hour, time.Millisecond)
	if err != nil || n != 5 {
		t.Fatalf("collectFences = %d, %v, want all five", n, err)
	}

	// Two removals a hold, the third past the bound: three holds and a look first.
	if got := f.countCalls("image-meta", "list"); got != 4 {
		t.Errorf("read the index %d times, want a look and three holds of two, two and one", got)
	}
}

// A BACKLOG IS COLLECTED A BATCH PER HOLD OF THE LOCK, until none is left.
func TestABacklogIsCollectedInBatches(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	index := c.cacheIndex()
	f.metadata[index] = map[string]string{}

	const backlog = 2*fenceCollectBatch + 7
	for i := range backlog {
		f.metadata[index][fenceKey(fmt.Sprintf("key-%d", i))] = strconv.Itoa(i + 1)
	}

	n, err := c.collectFences(t.Context(), time.Minute, time.Millisecond)
	if err != nil || n != backlog {
		t.Fatalf("collectFences = %d, %v, want all %d", n, err, backlog)
	}

	// ONE READ WITHOUT THE LOCK, then one a batch under it.
	if got := f.countCalls("image-meta", "list"); got != 4 {
		t.Errorf("read the index %d times for %d records, want a look and three batches", got, backlog)
	}

	if got := f.metadata[index][fenceCounterKey]; got != strconv.Itoa(backlog) {
		t.Errorf("the counter is %q, want %d", got, backlog)
	}
}

// THE FULL EVICTION PASS COLLECTS THEM, so the mechanism is used, not only correct.
func TestTheFullEvictionPassCollectsFences(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	f.metadata[c.cacheIndex()] = map[string]string{fenceKey("evicted-long-ago"): "3"}

	if err := c.Evict(t.Context(), time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}

	if _, ok := f.metadata[c.cacheIndex()][fenceKey("evicted-long-ago")]; ok {
		t.Error("the full eviction pass kept the fence record of a key nothing names")
	}
}

// NOT AFTER A RELEASE THAT MAY HAVE LEFT THE LOCK HELD: every writer waits on it,
// so the collection waits for the next pass, though a fence nothing names is there.
func TestNoFenceIsCollectedAfterAFailedLockRelease(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	cutOffLineage(t, f, c, "acme/api/go")
	f.metadata[c.cacheIndex()][fenceKey("nothing-names-this")] = "3"

	f.lockRemoveErrOn = f.lockRemoves + 1
	f.lockRemoveErr = errors.New("injected lock release failure")
	adds := f.lockAdds

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	if err := c.Evict(ctx, 7*24*time.Hour); err == nil {
		t.Fatal("Evict reported no failed release")
	}

	if f.lockAdds != adds+1 {
		t.Errorf("the pass asked for the cache lock %d time(s) after a release failed, want once",
			f.lockAdds-adds)
	}

	if _, ok := f.metadata[c.cacheIndex()][fenceKey("nothing-names-this")]; !ok {
		t.Error("a fence was collected after a release that may have left the lock held")
	}
}

package ceph

import (
	"context"
	"errors"
	"fmt"
	"strconv"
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

// A BATCH CUT SHORT HAS ALREADY RAISED THE COUNTER, so a key whose record went
// before the failure still goes forward.
func TestTheCounterCoversABatchBeforeItsFirstRemoval(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)
	index := c.cacheIndex()
	f.metadata[index] = map[string]string{fenceKey("a"): "5", fenceKey("b"): "8"}
	f.failMetaRemove = fenceKey("b")

	if _, err := c.collectFences(t.Context(), time.Minute, time.Millisecond); err == nil {
		t.Fatal("a failed removal was not reported")
	}

	if got := f.metadata[index][fenceCounterKey]; got != "8" {
		t.Errorf("the counter is %q after a batch over fences 5 and 8 failed part way, want 8", got)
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

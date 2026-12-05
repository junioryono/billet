package ceph

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// A JUDGEMENT THAT SPENDS THE SWEEP'S BUDGET IS PASSED OVER BY THE NEXT SWEEP, so a
// candidate slow to judge every time cannot hold back the superseded generations behind
// it in the sweep's order.
func TestASweepPassesOverAJudgementThatSpentItsBudget(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC()
	offset := time.Duration(0)
	twoHours := base.Add(-2 * time.Hour)

	f := newCacheFake()
	slow := expiredGeneration(twoHours.Add(-time.Minute), 'a')
	behind := expiredGeneration(twoHours, 'b')
	current := expiredGeneration(base, 'c')

	c := candidateClient(t, f)
	c.clock = func() time.Time { return base.Add(offset) }
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		// EVERY JUDGEMENT OF THE SLOW CANDIDATE SPENDS THE SWEEP'S BUDGET.
		if slices.Contains(args, "image-meta") && slices.Contains(args, "list") && slices.Contains(args, slow) {
			offset += supersededSweepBudget + time.Second
		}

		return f.run(ctx, bin, args)
	}
	f.freshVolume(base)

	addCandidate(f, slow, "deployment-1/node-2", twoHours, twoHours)
	for handle, at := range map[string]time.Time{behind: twoHours, current: base} {
		f.addVolume(handle)
		f.metadata[handle] = map[string]string{cacheMetaPrefix + "used_at": at.Format(time.RFC3339Nano)}
	}

	const key = "acme/api/go"
	record := func(handle string, usedAt time.Time) cachePointer {
		return cachePointer{Key: key, Generation: "gen-" + handle, Handle: handle, UsedAt: usedAt}
	}
	setIndexRecord(t, f, c, pointerKey(key), record(current, base))
	setIndexRecord(t, f, c, generationKey(key, "gen-"+current), record(current, base))
	setIndexRecord(t, f, c, generationKey(key, "gen-"+behind), record(behind, twoHours))

	// SAID BY THE CHECK RIGHT AFTER THE JUDGEMENT, never by the next generation's.
	if err := c.EvictSuperseded(t.Context()); err == nil ||
		!strings.Contains(err.Error(), "generation(s) after "+strings.TrimPrefix(slow, "billet-cache/")) {
		t.Fatalf("EvictSuperseded = %v, want the budget spent on the slow judgement", err)
	}

	if !f.images[behind] {
		t.Fatal("the first sweep reached the generation behind the slow judgement")
	}

	// ANOTHER NODE'S, SO THE NEXT JUDGEMENT OF IT IS REMEMBERED AND COSTS NOTHING; WHAT IS
	// ASKED HERE IS THAT THE NEXT SWEEP STARTS PAST IT.
	c.evictMu.Lock()
	delete(c.foreignCandidates, strings.TrimPrefix(slow, "billet-cache/"))
	c.evictMu.Unlock()

	// IT STARTS PAST THE SLOW CANDIDATE, TAKES THE GENERATION BEHIND IT, AND COMES ROUND
	// TO THE SLOW ONE LAST, which spends its budget again.
	if err := c.EvictSuperseded(t.Context()); err == nil || !strings.Contains(err.Error(), "was held") {
		t.Errorf("the second EvictSuperseded = %v, want it to come round to the slow judgement last", err)
	}

	if f.images[behind] {
		t.Error("the next sweep judged the slow candidate again before the generation behind it")
	}
}

// THE CLUSTER'S CLOCK IS READ ONCE FOR A WHILE: an older lower bound is still one, and a
// sweep under the cache lock need not ask the newest images again every ten minutes.
func TestTheClustersClockIsReusedBetweenSweeps(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	offset := time.Duration(0)
	f := newCacheFake()
	c := candidateClient(t, f)
	c.clock = func() time.Time { return now.Add(offset) }
	f.freshVolume(now)

	// THIS NODE'S, NAMED LONG AGO, CREATED BY THE CLUSTER JUST NOW: judged every sweep,
	// kept every sweep.
	kept := expiredGeneration(now.Add(-2*time.Hour), 'a')
	addCandidate(f, kept, candidateOwner, now, now.Add(-2*time.Hour))

	probes := func() int {
		n := 0
		for _, call := range f.calls {
			if slices.Contains(call, "info") && !slices.Contains(call, kept) {
				n++
			}
		}

		return n
	}

	for range 2 {
		if err := c.EvictSuperseded(t.Context()); err != nil {
			t.Fatalf("EvictSuperseded: %v", err)
		}
	}

	if n := probes(); n != 1 {
		t.Errorf("the cluster's clock was probed %d times over two sweeps, want once", n)
	}

	// AND READ AGAIN ONCE THE READING IS OLDER THAN ITS REUSE.
	offset = clusterClockReuse + time.Minute
	if err := c.EvictSuperseded(t.Context()); err != nil {
		t.Fatalf("EvictSuperseded: %v", err)
	}

	if n := probes(); n != 2 {
		t.Errorf("the cluster's clock was probed %d times once its reading was old, want twice", n)
	}

	if !f.images[kept] {
		t.Error("a candidate the cluster made just now was removed")
	}
}

// ANOTHER NODE'S CANDIDATE IS FORGOTTEN ONCE THE POOL NO LONGER LISTS IT.
func TestAForeignCandidateIsForgottenOnceItIsGone(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)

	f := newCacheFake()
	c := candidateClient(t, f)
	f.freshVolume(now)

	foreign := expiredGeneration(twoHours, 'a')
	addCandidate(f, foreign, "deployment-1/node-2", twoHours, twoHours)
	name := strings.TrimPrefix(foreign, "billet-cache/")

	if err := c.EvictSuperseded(t.Context()); err != nil {
		t.Fatalf("EvictSuperseded: %v", err)
	}

	if !c.foreignCandidate(name) {
		t.Fatal("another node's candidate was not remembered")
	}

	delete(f.images, foreign)
	if err := c.EvictSuperseded(t.Context()); err != nil {
		t.Fatalf("EvictSuperseded: %v", err)
	}

	if c.foreignCandidate(name) {
		t.Error("another node's candidate was remembered after the pool stopped listing it")
	}
}

// AN INDEX THAT CANNOT BE READ WHOLE, AS ONE JSON OBJECT, MAKES NOTHING UNRECORDED: here
// an absence is a permission, and a listing cut short would be one.
func TestAnIndexNotReadWholeJudgesNoCandidate(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)

	f := newCacheFake()
	c := candidateClient(t, f)
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "image-meta") && slices.Contains(args, c.cacheIndex()) &&
			slices.Contains(args, "json") {
			return []byte(`{"billet.cache.pointer.`), nil
		}

		return f.run(ctx, bin, args)
	}
	f.freshVolume(now)

	candidate := expiredGeneration(twoHours, 'a')
	addCandidate(f, candidate, candidateOwner, twoHours, twoHours)

	err := c.EvictSuperseded(t.Context())
	if err == nil || !strings.Contains(err.Error(), "no unrecorded candidate is judged") {
		t.Errorf("EvictSuperseded = %v, want the unread index said", err)
	}

	if !f.images[candidate] || f.ranWith("rm", candidate) {
		t.Error("a candidate was removed though the index could not be read whole")
	}
}

// ONLY THE CLONE'S EEXIST SPARES THE NAME: a candidate this call made whose freeze then
// exited 17 is its own, and its failed snapshot's cleanup removes it.
func TestAFailedFreezeRemovesTheCandidateItsCloneMade(t *testing.T) {
	t.Parallel()

	for name, lineage := range map[string]string{"a clone": "", "a compaction": "7"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			const key = "acme/api/npm"

			c := cacheClient(t, f)
			candidate, err := c.CandidateName(key)
			if err != nil {
				t.Fatalf("CandidateName: %v", err)
			}

			handle := "billet-cache/" + candidate
			c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
				if slices.Contains(args, "snap") && slices.Contains(args, "create") &&
					slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, handle+"@") }) {
					f.calls = append(f.calls, slices.Clone(args))

					return nil, fmt.Errorf("exit status 17: %w", cacheExitError{code: 17, message: "rbd: (17) File exists"})
				}

				return f.run(ctx, bin, args)
			}

			volume, err := c.Create(t.Context(), key, 1<<30)
			if err != nil {
				t.Fatalf("Create: %v", err)
			}

			if lineage != "" {
				volume.Generation = "earlier"
				f.metadata[volume.Handle] = map[string]string{cacheMetaPrefix + "lineage": lineage}
			}

			if _, err := c.snapshotNamedAt(t.Context(), volume, time.Now(), candidate); err == nil {
				t.Fatal("a snapshot whose freeze failed succeeded")
			}

			if f.images[handle] || !f.ranWith("rm", handle) {
				t.Error("the failed snapshot's cleanup kept the candidate its clone made")
			}
		})
	}
}

// A CANDIDATE A CLONE STILL READS IS KEPT, and said, by its discard.
func TestDiscardingACandidateAClonesReadsKeepsIt(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	const key = "acme/api/go"

	f := newCacheFake()
	c := candidateClient(t, f)

	candidate := expiredGeneration(now, 'a')
	addCandidate(f, candidate, candidateOwner, now, now)
	f.metadata[candidate][cacheMetaPrefix+"key"] = cacheDigest(key)
	f.parents["billet-cache/cache-v-1-reader"] = candidate + "@gen"

	err := c.DiscardCandidate(t.Context(), key, strings.TrimPrefix(candidate, "billet-cache/"))
	if err == nil || !strings.Contains(err.Error(), "a clone still reads candidate") {
		t.Errorf("DiscardCandidate = %v, want the clone that reads it said", err)
	}

	if !f.images[candidate] {
		t.Error("a candidate a clone reads was removed")
	}
}

// WHY A KEY'S GENERATION IS KEPT IS COULD-NOT-TELL WHILE ONE OF ITS RECORDS CANNOT BE
// READ, and its freshness is the image's own use, as eviction reads it, never the index's.
func TestSupersededReasonsReadAsEvictionReads(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)
	const key = "acme/api/go"

	f := newCacheFake()
	c := candidateClient(t, f)
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		switch {
		case slices.Contains(args, "snap") && slices.Contains(args, "ls"):
			return []byte(`[]`), nil
		case slices.Contains(args, "children"):
			return []byte(`[]`), nil
		}

		return f.run(ctx, bin, args)
	}

	current := expiredGeneration(now, 'a')
	imageFresh := expiredGeneration(twoHours, 'b')
	indexFresh := expiredGeneration(twoHours, 'c')

	for handle, used := range map[string]time.Time{current: now, imageFresh: now.Add(-10 * time.Minute),
		indexFresh: twoHours} {
		f.addVolume(handle)
		f.metadata[handle] = map[string]string{cacheMetaPrefix + "used_at": used.Format(time.RFC3339Nano)}
	}

	record := func(handle string, usedAt time.Time) cachePointer {
		return cachePointer{Key: key, Generation: "gen-" + handle, Handle: handle, UsedAt: usedAt}
	}
	setIndexRecord(t, f, c, pointerKey(key), record(current, now))
	setIndexRecord(t, f, c, generationKey(key, "gen-"+imageFresh), record(imageFresh, twoHours))
	setIndexRecord(t, f, c, generationKey(key, "gen-"+indexFresh), record(indexFresh, now))

	reasons, err := c.SupersededReasons(t.Context(), key)
	if err != nil {
		t.Fatalf("SupersededReasons: %v", err)
	}

	got := map[string]SupersededReason{}
	for _, r := range reasons {
		got[r.Handle] = r.Reason
	}

	if got[imageFresh] != ReasonFresh || got[indexFresh] != ReasonSweep {
		t.Errorf("reasons %v, want the image used ten minutes ago fresh and the one used two hours ago not, "+
			"whatever the index says", got)
	}

	f.metadata[c.cacheIndex()][generationKey(key, "torn")] = "{"
	if _, err := c.SupersededReasons(t.Context(), key); err == nil ||
		!strings.Contains(err.Error(), "could not be read") {
		t.Errorf("SupersededReasons with an unread record = %v, want could-not-tell", err)
	}
}

package ceph

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// A JUDGEMENT THAT PROVES A CANDIDATE ABANDONED BUT SPENDS THE ROUND'S BUDGET REMOVES
// NOTHING: the removal would add to a lock every writer waits on.
func TestAnAbandonedCandidateWhoseJudgementSpentTheBudgetIsKept(t *testing.T) {
	t.Parallel()

	base := time.Now().UTC()
	offset := time.Duration(0)
	twoHours := base.Add(-2 * time.Hour)

	f := newCacheFake()
	candidate := expiredGeneration(twoHours, 'a')

	c := candidateClient(t, f)
	c.clock = func() time.Time { return base.Add(offset) }
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "info") && slices.Contains(args, candidate) {
			offset += supersededSweepBudget + time.Second
		}

		return f.run(ctx, bin, args)
	}
	f.freshVolume(base)
	addCandidate(f, candidate, candidateOwner, twoHours, twoHours)

	err := c.EvictSuperseded(t.Context())
	if err == nil || !strings.Contains(err.Error(), "generation(s) after") {
		t.Errorf("EvictSuperseded = %v, want the budget the judgement spent said", err)
	}

	if !f.images[candidate] || f.ranWith("rm", candidate) {
		t.Error("a candidate was removed after its judgement had spent the round's budget")
	}
}

// THE FULL PASS ASKS A CANDIDATE'S NAME TOO: one named within the hour is kept, however
// old its writer's copied use and its creation look.
func TestTheFullPassKeepsACandidateNamedWithinTheHour(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)

	f := newCacheFake()
	c := candidateClient(t, f)
	f.freshVolume(now)

	named := expiredGeneration(now.Add(-30*time.Minute), 'a')
	addCandidate(f, named, candidateOwner, twoHours, twoHours)

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}

	if !f.images[named] || f.ranWith("rm", named) {
		t.Error("the full pass removed a candidate named within the hour")
	}
}

// A CLIENT THAT MAPS FOR NO NODE JUDGES NO CANDIDATE, even one whose maker is recorded
// as none, and removes none by a discard either.
func TestAClientMappingForNoNodeTakesNoCandidate(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)
	const key = "acme/api/go"

	f := newCacheFake()
	c := evictingClient(t, f, f.run)
	f.freshVolume(now)

	candidate := expiredGeneration(twoHours, 'a')
	addCandidate(f, candidate, "", twoHours, twoHours)
	f.metadata[candidate][mapperKey] = ""
	f.metadata[candidate][cacheMetaPrefix+"key"] = cacheDigest(key)

	if err := c.EvictSuperseded(t.Context()); err != nil {
		t.Fatalf("EvictSuperseded: %v", err)
	}

	err := c.DiscardCandidate(t.Context(), key, strings.TrimPrefix(candidate, "billet-cache/"))
	if err == nil || !strings.Contains(err.Error(), "does not say this node made it") {
		t.Errorf("DiscardCandidate = %v, want a client mapping for no node refused", err)
	}

	if !f.images[candidate] || f.ranWith("rm", candidate) {
		t.Error("a client mapping for no node removed a candidate")
	}
}

// A COLD VOLUME SAYS WHICH KEY IT IS FOR, as a clone of a generation does, so the
// candidate its snapshot clones from it says so even before its own metadata.
func TestACreatedVolumeSaysItsKey(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f, WithMapOwner(candidateOwner))
	const key = "acme/api/npm"

	volume, err := c.Create(t.Context(), key, 1<<30)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if got := f.metadata[volume.Handle][cacheMetaPrefix+"key"]; got != cacheDigest(key) {
		t.Errorf("the created volume records key %q, want its digest %q", got, cacheDigest(key))
	}
}

// A DISCARD READS AN INDEX THAT IS NOT THERE AS COULD-NOT-TELL, never as one recording
// nothing: an absence is its permission.
func TestADiscardWithNoIndexRemovesNothing(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	const key = "acme/api/go"

	f := newCacheFake()
	c := candidateClient(t, f)
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if slices.Contains(args, "image-meta") && slices.Contains(args, c.cacheIndex()) {
			return nil, cacheExitError{code: 2, message: "rbd: error opening image .cache-index: (2) No such file or directory"}
		}

		return f.run(ctx, bin, args)
	}

	candidate := expiredGeneration(now, 'a')
	addCandidate(f, candidate, candidateOwner, now, now)
	f.metadata[candidate][cacheMetaPrefix+"key"] = cacheDigest(key)

	if err := c.DiscardCandidate(t.Context(), key, strings.TrimPrefix(candidate, "billet-cache/")); err == nil ||
		!strings.Contains(err.Error(), "list the cache index") {
		t.Errorf("DiscardCandidate = %v, want the index it could not read said", err)
	}

	if !f.images[candidate] || f.ranWith("rm", candidate) {
		t.Error("a candidate was removed with no index to read")
	}
}

// WHY A KEY'S GENERATIONS ARE KEPT LEAVES OUT ONE THE POOL NO LONGER LISTS, and calls a use
// it cannot date could-not-tell, as eviction keeps one.
func TestSupersededReasonsLeaveOutTheGoneAndDateOnlyWhatTheyCan(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	const key = "acme/api/go"

	f := newCacheFake()
	c := candidateClient(t, f)

	current := expiredGeneration(now, 'a')
	gone := expiredGeneration(now, 'b')
	undated := "billet-cache/cache-g-not-a-time"
	f.addVolume(current)
	f.addVolume(undated)

	record := func(handle string) cachePointer {
		return cachePointer{Key: key, Generation: "gen-" + handle, Handle: handle, UsedAt: now}
	}
	setIndexRecord(t, f, c, pointerKey(key), record(current))
	for _, handle := range []string{current, gone, undated} {
		setIndexRecord(t, f, c, generationKey(key, "gen-"+handle), record(handle))
	}

	reasons, err := c.SupersededReasons(t.Context(), key)
	if err != nil {
		t.Fatalf("SupersededReasons: %v", err)
	}

	if len(reasons) != 1 || reasons[0].Handle != undated || reasons[0].Reason != ReasonUnread {
		t.Errorf("reasons %+v, want the undatable generation alone, could-not-tell", reasons)
	}
}

// THE REFUSALS SAY WHY.
func TestCandidateRefusalsSayWhy(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := candidateClient(t, f)

	if err := c.DiscardCandidate(t.Context(), "acme/api/go", "cache-v-1-"+strings.Repeat("a", 24)); err == nil ||
		!strings.Contains(err.Error(), "is not a candidate's name") {
		t.Errorf("DiscardCandidate of a volume's name = %v", err)
	}

	volume, err := c.Create(t.Context(), "acme/api/go", 1<<30)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if _, err := c.SnapshotAs(t.Context(), volume, "cache-v-1-"+strings.Repeat("a", 24)); err == nil ||
		!strings.Contains(err.Error(), "is not a name CandidateName gives") {
		t.Errorf("SnapshotAs of a volume's name = %v", err)
	}
}

// A JUDGEMENT RUNS WITHIN WHAT THE ROUND HAS LEFT OF ITS BUDGET: each command it asks of rbd
// carries a deadline no later than the budget's end.
func TestACandidatesJudgementIsBoundByTheRoundsBudget(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)

	f := newCacheFake()
	candidate := expiredGeneration(twoHours, 'a')

	// THE ROUND'S WHOLE READ OF THE INDEX, ASKED BEFORE A CANDIDATE IS JUDGED, SPENDS ALL BUT
	// TWO SECONDS OF ITS BUDGET.
	var deadlines []time.Duration
	offset, spent := time.Duration(0), false
	c := candidateClient(t, f)
	c.clock = func() time.Time { return now.Add(offset) }
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if !spent && slices.Contains(args, "--format") && slices.Contains(args, "image-meta") &&
			slices.Contains(args, c.cacheIndex()) {
			spent, offset = true, supersededSweepBudget-2*time.Second
		}
		if slices.Contains(args, candidate) && slices.Contains(args, "image-meta") {
			left := time.Duration(-1)
			if deadline, ok := ctx.Deadline(); ok {
				left = time.Until(deadline)
			}
			deadlines = append(deadlines, left)
		}

		return f.run(ctx, bin, args)
	}
	f.freshVolume(now)
	addCandidate(f, candidate, candidateOwner, twoHours, twoHours)

	if err := c.EvictSuperseded(t.Context()); err != nil {
		t.Fatalf("EvictSuperseded: %v", err)
	}

	if len(deadlines) == 0 {
		t.Fatal("the candidate was never judged")
	}

	// ITS JUDGEMENT'S FIRST READ, OF THE MAKER IT RECORDS.
	if left := deadlines[0]; left < 0 || left > 2*time.Second {
		t.Errorf("the judgement's first read had %v left, want at most the two seconds the round had", left)
	}
}

// A CANDIDATE THAT DOES NOT SAY IT IS THIS NODE'S IS REFUSED BEFORE THE CACHE LOCK IS
// ASKED FOR: a refusal that will always come costs no wait on the lock every writer waits on.
func TestADiscardRefusesAnotherNodesCandidateWithoutTheLock(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	const key = "acme/api/go"

	f := newCacheFake()
	c := candidateClient(t, f)

	candidate := expiredGeneration(now, 'a')
	addCandidate(f, candidate, "another-node", now, now)
	f.metadata[candidate][cacheMetaPrefix+"key"] = cacheDigest(key)

	err := c.DiscardCandidate(t.Context(), key, strings.TrimPrefix(candidate, "billet-cache/"))
	if err == nil || !strings.Contains(err.Error(), "does not say this node made it") {
		t.Errorf("DiscardCandidate = %v, want another node's candidate refused", err)
	}

	for _, call := range f.calls {
		if slices.Contains(call, "lock") {
			t.Errorf("a refused discard ran %v", call)
		}
	}
}

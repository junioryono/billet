package ceph

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// EACH CLOCK IS ASKED ON ITS OWN: a candidate named within the hour is kept whatever the
// cluster says, and one the node's clock calls old is kept, and said, while the newest
// creation the cluster reports is within its hour.
func TestAnAbandonedCandidateIsAgedByItsNameAndTheClustersClock(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)

	t.Run("named within the hour", func(t *testing.T) {
		t.Parallel()

		f := newCacheFake()
		c := candidateClient(t, f)
		f.freshVolume(now)

		named := expiredGeneration(now.Add(-30*time.Minute), 'a')
		addCandidate(f, named, candidateOwner, twoHours, twoHours)

		if err := c.EvictSuperseded(t.Context()); err != nil {
			t.Fatalf("EvictSuperseded: %v", err)
		}

		if !f.images[named] || f.ranWith("rm", named) {
			t.Error("the sweep removed a candidate named within the hour")
		}
	})

	t.Run("old by this node's clock alone", func(t *testing.T) {
		t.Parallel()

		f := newCacheFake()
		c := candidateClient(t, f)

		// NO IMAGE NEWER THAN THE CANDIDATE: the cluster's clock reads its own creation.
		candidate := expiredGeneration(twoHours, 'a')
		addCandidate(f, candidate, candidateOwner, twoHours, twoHours)

		err := c.EvictSuperseded(t.Context())
		if err == nil || !strings.Contains(err.Error(), "cannot be proved") {
			t.Errorf("EvictSuperseded = %v, want the candidate's age said unproved", err)
		}

		if !f.images[candidate] || f.ranWith("rm", candidate) {
			t.Error("the sweep removed a candidate whose age only this node's clock vouches for")
		}
	})
}

// A CANDIDATE THE FULL PASS CANNOT JUDGE ABANDONED IS JUDGED AS BEFORE, by the retention
// every unrecorded image had: past it, it goes; within it, it is kept.
func TestTheFullPassJudgesAnUnjudgedCandidateByItsRetention(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	eightDays := now.Add(-8 * 24 * time.Hour)
	twoHours := now.Add(-2 * time.Hour)

	f := newCacheFake()
	c := candidateClient(t, f)
	f.freshVolume(now)
	f.sessionsErr = errors.New("a torn session record")

	expired := expiredGeneration(eightDays, 'a')
	recent := expiredGeneration(twoHours, 'b')
	addCandidate(f, expired, candidateOwner, eightDays, eightDays)
	addCandidate(f, recent, candidateOwner, twoHours, twoHours)

	err := c.Evict(t.Context(), 7*24*time.Hour)
	if err == nil || !strings.Contains(err.Error(), "a torn session record") {
		t.Errorf("Evict = %v, want the unreadable sessions said", err)
	}

	if f.images[expired] || !f.ranWith("rm", expired) {
		t.Error("the full pass kept an unrecorded candidate past its retention")
	}

	if !f.images[recent] || f.ranWith("rm", recent) {
		t.Error("the full pass removed an unrecorded candidate within its retention it could not judge")
	}
}

// ANOTHER NODE'S CANDIDATE IS ASKED ABOUT ONCE A PROCESS: who made it never changes, and
// every sweep under the cache lock would otherwise read it again.
func TestAnotherNodesCandidateIsReadOnce(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)

	f := newCacheFake()
	c := candidateClient(t, f)
	f.freshVolume(now)

	foreign := expiredGeneration(twoHours, 'a')
	addCandidate(f, foreign, "deployment-1/node-2", twoHours, twoHours)

	for range 3 {
		if err := c.EvictSuperseded(t.Context()); err != nil {
			t.Fatalf("EvictSuperseded: %v", err)
		}
	}

	reads := 0
	for _, call := range f.calls {
		if slices.Contains(call, "image-meta") && slices.Contains(call, "list") && slices.Contains(call, foreign) {
			reads++
		}
	}

	if reads != 1 || !f.images[foreign] {
		t.Errorf("another node's candidate was read %d times and kept %t, want read once and kept", reads,
			f.images[foreign])
	}
}

// A RECORD THAT DOES NOT DECODE STILL NAMES WHAT IT NAMES: a candidate whose only record
// cannot be read is not unrecorded.
func TestACandidateAnUndecodableRecordNamesIsKept(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)

	f := newCacheFake()
	c := candidateClient(t, f)
	f.freshVolume(now)

	candidate := expiredGeneration(twoHours, 'a')
	addCandidate(f, candidate, candidateOwner, twoHours, twoHours)
	setIndexRecord(t, f, c, pointerKey("acme/api/go"), cachePointer{Key: "acme/api/go", Generation: "g",
		Handle: expiredGeneration(now, 'b'), UsedAt: now})
	f.metadata[c.cacheIndex()][generationKey("acme/api/go", "torn")] = `{"handle":"` + candidate

	if err := c.EvictSuperseded(t.Context()); err != nil {
		t.Fatalf("EvictSuperseded: %v", err)
	}

	if !f.images[candidate] || f.ranWith("rm", candidate) {
		t.Error("the sweep removed a candidate a record it could not decode names")
	}
}

// A DISCARD OF A RECORDED CANDIDATE TOUCHES NOTHING OF IT: not its snapshots either, whose
// purge alone would leave a published generation nothing can clone.
func TestDiscardingARecordedCandidateLeavesItsSnapshots(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	const key = "acme/api/go"

	f := newCacheFake()
	c := candidateClient(t, f)

	recorded := expiredGeneration(now, 'a')
	addCandidate(f, recorded, candidateOwner, now, now)
	f.metadata[recorded][cacheMetaPrefix+"key"] = cacheDigest(key)
	f.snapshots[recorded+"@gen-a"] = true
	setIndexRecord(t, f, c, generationKey(key, "gen-a"), cachePointer{Key: key, Generation: "gen-a",
		Handle: recorded, UsedAt: now})

	_, name, _ := strings.Cut(recorded, "/")
	if err := c.DiscardCandidate(t.Context(), key, name); err != nil {
		t.Fatalf("DiscardCandidate: %v", err)
	}

	// ITS OWN METADATA IS READ, and nothing else is run on it.
	for _, call := range f.calls {
		if slices.Contains(call, recorded) && !slices.Contains(call, c.cacheIndex()) &&
			(!slices.Contains(call, "image-meta") || !slices.Contains(call, "list")) {
			t.Errorf("a discard of a recorded candidate ran %v on it", call)
		}
	}

	if !f.snapshots[recorded+"@gen-a"] {
		t.Error("the recorded candidate's snapshot is gone")
	}
}

// THE STATUS COUNTS AS UNRECORDED ONLY WHAT EVICTION WOULD: not a generation a live active
// record holds, and not one a record it could not decode names.
func TestTheUnrecordedCountIsEvictionsOwn(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()

	f := newCacheFake()
	c := candidateClient(t, f)

	unrecorded := expiredGeneration(now, 'a')
	active := expiredGeneration(now, 'b')
	torn := expiredGeneration(now, 'c')

	for _, handle := range []string{unrecorded, active, torn} {
		f.addVolume(handle)
	}

	f.metadata[c.cacheIndex()] = map[string]string{
		activeKey("lease-1"): `{"key":"k","handle":"` + active + `","expires":"` +
			now.Add(time.Hour).Format(time.RFC3339Nano) + `"}`,
		generationKey("k", "torn"): `{"handle":"` + torn,
	}

	report, err := c.keyGenerationsAt(t.Context(), now)
	if err != nil {
		t.Fatalf("KeyGenerations: %v", err)
	}

	if report.Unrecorded != 1 {
		t.Errorf("Unrecorded = %d, want only the candidate nothing names", report.Unrecorded)
	}
}

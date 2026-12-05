package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// candidateOwner is the node a test's client maps writable volumes for.
const candidateOwner = "deployment-1/node-1"

// candidateClient is evictingClient for a node that names itself as volumes' mapper.
func candidateClient(t *testing.T, f *cacheFake) *Client {
	t.Helper()

	c, err := New(valid(), WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"),
		withRunner(f.run), WithCacheSessions(f.readSessions), WithMapOwner(candidateOwner))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

// addCandidate lists a generation image no record names, made at made by its name and
// created by the cluster at created, recording mapper as the node that mapped its writer.
func addCandidate(f *cacheFake, handle, mapper string, created, used time.Time) {
	f.addVolume(handle)
	f.created[handle] = created
	f.metadata[handle] = map[string]string{cacheMetaPrefix + "used_at": used.Format(time.RFC3339Nano)}
	if mapper != "" {
		f.metadata[handle][mapperKey] = mapper
	}
}

// AN ABANDONED CANDIDATE GOES AN HOUR AFTER IT WAS MADE, ON PROOF (#1523). One that no
// record names, that records this node as its writer's mapper, that no session of this
// node names and that the cluster made over an hour ago is removed by the superseded
// sweep, since it keeps every superseded generation of its lineage. Every candidate that
// fails one proof is kept: a session names it, another node made it, its maker is not
// recorded, it was named or created within the hour, or a record names it.
func TestAnAbandonedCandidateGoesWithinTheHourOnlyOnProof(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)
	halfHour := now.Add(-30 * time.Minute)

	f := newCacheFake()
	c := candidateClient(t, f)
	f.freshVolume(now)

	abandoned := expiredGeneration(twoHours, 'a')
	inSession := expiredGeneration(twoHours, 'b')
	foreign := expiredGeneration(twoHours, 'c')
	makerUnknown := expiredGeneration(twoHours, 'd')
	namedRecently := expiredGeneration(halfHour, 'e')
	createdRecently := expiredGeneration(twoHours, '0')
	recorded := expiredGeneration(twoHours, '1')
	current := expiredGeneration(twoHours, '2')

	addCandidate(f, abandoned, candidateOwner, twoHours, twoHours)
	addCandidate(f, inSession, candidateOwner, twoHours, twoHours)
	addCandidate(f, foreign, "deployment-1/node-2", twoHours, twoHours)
	addCandidate(f, makerUnknown, "", twoHours, twoHours)
	addCandidate(f, namedRecently, candidateOwner, halfHour, halfHour)
	addCandidate(f, createdRecently, candidateOwner, halfHour, twoHours)
	addCandidate(f, recorded, candidateOwner, twoHours, twoHours)
	addCandidate(f, current, candidateOwner, twoHours, now)

	_, inSessionName, _ := strings.Cut(inSession, "/")
	f.inSession = map[string]bool{inSessionName: true}

	const key = "acme/api/go"
	record := func(handle string, usedAt time.Time) cachePointer {
		return cachePointer{Key: key, Generation: "gen-" + handle, Handle: handle, UsedAt: usedAt,
			RetentionHours: 7 * 24}
	}
	setIndexRecord(t, f, c, pointerKey(key), record(current, now))
	setIndexRecord(t, f, c, generationKey(key, "gen-"+current), record(current, now))
	// A RECORD WITH NO POINTER OF ITS KEY: a publication stopped between the two.
	setIndexRecord(t, f, c, generationKey("acme/api/other", "gen-"+recorded), cachePointer{
		Key: "acme/api/other", Generation: "gen-" + recorded, Handle: recorded, UsedAt: twoHours})

	if err := c.EvictSuperseded(t.Context()); err != nil {
		t.Fatalf("EvictSuperseded: %v", err)
	}

	if f.images[abandoned] || !f.ranWith("rm", abandoned) {
		t.Error("the sweep kept a candidate abandoned on this node over an hour ago")
	}

	for handle, why := range map[string]string{
		inSession:       "a candidate a session of this node names",
		foreign:         "another node's candidate",
		makerUnknown:    "a candidate whose maker is not recorded",
		namedRecently:   "a candidate named within the hour",
		createdRecently: "a candidate the cluster created within the hour",
		recorded:        "a candidate a record names",
		current:         "the key's current generation",
	} {
		if !f.images[handle] || f.ranWith("rm", handle) {
			t.Errorf("the sweep removed %s (%s)", why, handle)
		}
	}
}

// A NODE'S SESSIONS THAT CANNOT BE READ ABANDON NOTHING: every unrecorded candidate is
// kept and the sweep says why, never reading could-not-tell as no session.
func TestUnreadableSessionsKeepEveryUnrecordedCandidate(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)

	f := newCacheFake()
	c := candidateClient(t, f)
	f.freshVolume(now)
	f.sessionsErr = errors.New("a torn session record")

	candidate := expiredGeneration(twoHours, 'a')
	addCandidate(f, candidate, candidateOwner, twoHours, twoHours)

	err := c.EvictSuperseded(t.Context())
	if err == nil || !strings.Contains(err.Error(), "a torn session record") {
		t.Errorf("EvictSuperseded = %v, want the unreadable sessions said", err)
	}

	if !f.images[candidate] || f.ranWith("rm", candidate) {
		t.Error("the sweep removed a candidate though this node's sessions could not be read")
	}
}

// A CLIENT THAT MAPS FOR NO NODE ABANDONS NOTHING, since no candidate can be proved its
// own, and the full pass keeps an unrecorded candidate for the retention, as before.
func TestAClientWithoutAMapOwnerKeepsUnrecordedCandidates(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)

	f := newCacheFake()
	c := evictingClient(t, f, f.run)
	f.freshVolume(now)

	candidate := expiredGeneration(twoHours, 'a')
	addCandidate(f, candidate, candidateOwner, twoHours, twoHours)

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}

	if !f.images[candidate] || f.ranWith("rm", candidate) {
		t.Error("a client mapping for no node removed an unrecorded candidate within its retention")
	}
}

// A CANDIDATE IS DISCARDED UNDER THE CACHE LOCK, AND ONLY ONE NOTHING RECORDS (#1523).
// One a record names is a publication that landed and is kept; one another key made, or
// this host maps, is kept and said; one that is gone is nothing to remove; and the
// removal is `rbd rm`, never the trash.
func TestDiscardCandidateRemovesOnlyWhatNoRecordNames(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	const key = "acme/api/go"

	f := newCacheFake()
	c := candidateClient(t, f)

	unrecorded := expiredGeneration(now, 'a')
	recorded := expiredGeneration(now, 'b')
	otherKey := expiredGeneration(now, 'c')
	mapped := expiredGeneration(now, 'd')

	for _, handle := range []string{unrecorded, recorded, otherKey, mapped} {
		addCandidate(f, handle, candidateOwner, now, now)
		f.metadata[handle][cacheMetaPrefix+"key"] = cacheDigest(key)
	}
	f.metadata[otherKey][cacheMetaPrefix+"key"] = cacheDigest("acme/api/docker")
	f.mappings["/dev/rbd7"] = mapped
	setIndexRecord(t, f, c, generationKey(key, "gen-b"), cachePointer{Key: key, Generation: "gen-b",
		Handle: recorded, UsedAt: now})

	name := func(handle string) string {
		_, n, _ := strings.Cut(handle, "/")

		return n
	}

	if err := c.DiscardCandidate(t.Context(), key, name(unrecorded)); err != nil {
		t.Fatalf("DiscardCandidate(unrecorded): %v", err)
	}

	if f.images[unrecorded] || !f.ranWith("rm", unrecorded) || trashMoved(f, unrecorded) {
		t.Error("an unrecorded candidate was not removed with rbd rm")
	}

	// THE INDEX IS READ UNDER THE LOCK EVERY PUBLICATION TAKES, AND THE REMOVAL WAITS
	// FOR NONE: once no record names it, nothing can record it.
	taken, released := f.callIndex("lock", "add"), f.callIndex("lock", "rm")
	read := slices.IndexFunc(f.calls, func(call []string) bool {
		return slices.Contains(call, "image-meta") && slices.Contains(call, c.cacheIndex())
	})
	if removed := f.callIndex("rm", unrecorded); taken < 0 || read < taken || released < read || removed < released {
		t.Errorf("the index was read at call %d and the candidate removed at %d, want the read inside the lock "+
			"(taken %d, released %d) and the removal after it", read, removed, taken, released)
	}

	if err := c.DiscardCandidate(t.Context(), key, name(recorded)); err != nil {
		t.Errorf("DiscardCandidate(recorded) = %v, want a landed publication kept quietly", err)
	}

	if !f.images[recorded] || f.ranWith("rm", recorded) {
		t.Error("a candidate a record names was removed")
	}

	// NO KEY AND ANOTHER MAKER ARE NOT A MATCH: only a positive one removes.
	keyless := expiredGeneration(now, 'e')
	addCandidate(f, keyless, candidateOwner, now, now)
	otherMaker := expiredGeneration(now, 'f')
	addCandidate(f, otherMaker, "deployment-1/node-2", now, now)
	f.metadata[otherMaker][cacheMetaPrefix+"key"] = cacheDigest(key)

	for handle, want := range map[string]string{
		otherKey:   "does not say it is a candidate of the key it was given",
		keyless:    "does not say it is a candidate of the key it was given",
		otherMaker: "does not say this node made it",
		mapped:     "is mapped on this host",
	} {
		err := c.DiscardCandidate(t.Context(), key, name(handle))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("DiscardCandidate(%s) = %v, want %q", handle, err, want)
		}

		if !f.images[handle] || f.ranWith("rm", handle) {
			t.Errorf("DiscardCandidate removed %s", handle)
		}
	}

	if err := c.DiscardCandidate(t.Context(), key, name(unrecorded)); err != nil {
		t.Errorf("DiscardCandidate of one already gone = %v, want nothing to remove", err)
	}

	if err := c.DiscardCandidate(t.Context(), key, "cache-v-1-"+strings.Repeat("a", 24)); err == nil {
		t.Error("DiscardCandidate took a name that is not a candidate's")
	}
}

// A SNAPSHOT MAKES ITS CANDIDATE UNDER THE NAME IT WAS GIVEN, and refuses a name the pool
// already lists before it does anything: a failed snapshot's cleanup removes its
// candidate, and a name given twice would have it remove an image it never made.
func TestSnapshotAsMakesTheNamedCandidateAndRefusesATakenName(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f, WithMapOwner(candidateOwner))
	const key = "acme/api/npm"

	name, err := c.CandidateName(key)
	if err != nil {
		t.Fatalf("CandidateName: %v", err)
	}

	if kind, _, ok := cacheImageName(name); !ok || kind != "g" {
		t.Fatalf("CandidateName = %q, want a generation's name", name)
	}

	volume, err := c.Create(t.Context(), key, 1<<30)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	candidate, err := c.SnapshotAs(t.Context(), volume, name)
	if err != nil {
		t.Fatalf("SnapshotAs: %v", err)
	}

	if candidate.Handle != "billet-cache/"+name || !f.images[candidate.Handle] {
		t.Errorf("SnapshotAs made %q, want the candidate named %q", candidate.Handle, name)
	}

	taken := expiredGeneration(time.Now(), 'e')
	f.addVolume(taken)

	again, err := c.Create(t.Context(), key, 1<<30)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	calls := len(f.calls)
	_, takenName, _ := strings.Cut(taken, "/")

	if _, err := c.SnapshotAs(t.Context(), again, takenName); err == nil ||
		!strings.Contains(err.Error(), "already exists") {
		t.Errorf("SnapshotAs of a taken name = %v, want it refused", err)
	}

	if !f.images[taken] || !f.images[again.Handle] {
		t.Error("a refused SnapshotAs removed the taken image or the volume")
	}

	for _, call := range f.calls[calls:] {
		if !slices.Contains(call, "info") {
			t.Errorf("a refused SnapshotAs ran %v, want nothing but its look", call)
		}
	}

	if _, err := c.SnapshotAs(t.Context(), again, "cache-v-1-"+strings.Repeat("a", 24)); err == nil {
		t.Error("SnapshotAs took a name that is not a generation's")
	}
}

// A CLONE THAT FINDS ITS NAME TAKEN LEAVES THAT IMAGE ALONE: whatever named it, the
// cleanup of the failed snapshot removes only a candidate this call made.
func TestAFailedSnapshotNeverRemovesAnImageItsCloneFoundTaken(t *testing.T) {
	t.Parallel()

	// A CLONE, AND A COMPACTION'S, which at the lineage limit clones and flattens.
	for name, lineage := range map[string]string{"a clone": "", "a compaction": "7"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			const key = "acme/api/npm"
			taken := expiredGeneration(time.Now(), 'e')
			f.addVolume(taken)

			c := cacheClient(t, f, withRunner(func(ctx context.Context, bin string, args []string) ([]byte, error) {
				if slices.Contains(args, "clone") && slices.Contains(args, taken) {
					f.calls = append(f.calls, slices.Clone(args))

					return nil, fmt.Errorf("exit status 17: %w", cacheExitError{code: 17,
						message: "rbd: create error: (17) File exists"})
				}

				return f.run(ctx, bin, args)
			}))

			volume, err := c.Create(t.Context(), key, 1<<30)
			if err != nil {
				t.Fatalf("Create: %v", err)
			}

			if lineage != "" {
				volume.Generation = "earlier"
				f.metadata[volume.Handle] = map[string]string{cacheMetaPrefix + "lineage": lineage}
			}

			_, taken2, _ := strings.Cut(taken, "/")
			if _, err := c.snapshotNamedAt(t.Context(), volume, time.Now(), taken2); err == nil {
				t.Fatal("a snapshot whose clone found its name taken succeeded")
			}

			if !f.ranWith("clone", taken) || (lineage != "" && !f.ranWith("--image-feature", taken)) {
				t.Fatalf("the snapshot never asked for the taken name: %v", f.calls)
			}

			if !f.images[taken] || f.ranWith("rm", taken) || f.ranWith("purge", taken) {
				t.Error("the failed snapshot's cleanup removed the image its clone found taken")
			}
		})
	}
}

// THE INDEX'S REASONS ARE COUNTED BY KEY, AND THE POOL'S UNRECORDED CANDIDATES BESIDE
// THEM (#1523), from the same two commands as before.
func TestKeyGenerationsSaysWhatTheIndexKeepsAndWhatNoRecordNames(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)

	f := newCacheFake()
	c := candidateClient(t, f)

	const key = "acme/api/go"
	current := expiredGeneration(now, 'a')
	fresh := expiredGeneration(now, 'b')
	held := expiredGeneration(twoHours, 'c')
	waiting := expiredGeneration(twoHours, 'd')
	unrecorded := expiredGeneration(twoHours, 'e')

	for _, handle := range []string{current, fresh, held, waiting, unrecorded} {
		f.addVolume(handle)
	}

	record := func(handle string, usedAt time.Time) cachePointer {
		return cachePointer{Key: key, Generation: "gen-" + handle, Handle: handle, UsedAt: usedAt}
	}
	setIndexRecord(t, f, c, pointerKey(key), record(current, now))
	setIndexRecord(t, f, c, generationKey(key, "gen-"+current), record(current, now))
	setIndexRecord(t, f, c, generationKey(key, "gen-"+fresh), record(fresh, now.Add(-10*time.Minute)))
	setIndexRecord(t, f, c, generationKey(key, "gen-"+held), record(held, twoHours))
	setIndexRecord(t, f, c, generationKey(key, "gen-"+waiting), record(waiting, twoHours))

	active, err := json.Marshal(cacheActive{Key: key, Handle: held, Expires: now.Add(time.Hour)})
	if err != nil {
		t.Fatalf("encode active record: %v", err)
	}
	f.metadata[c.cacheIndex()][activeKey("lease-1")] = string(active)

	expired, err := json.Marshal(cacheActive{Key: key, Handle: waiting, Expires: now.Add(-time.Minute)})
	if err != nil {
		t.Fatalf("encode active record: %v", err)
	}
	f.metadata[c.cacheIndex()][activeKey("lease-2")] = string(expired)

	calls := len(f.calls)

	report, err := c.keyGenerationsAt(t.Context(), now)
	if err != nil {
		t.Fatalf("KeyGenerations: %v", err)
	}

	if n := len(f.calls) - calls; n != 2 {
		t.Errorf("KeyGenerations ran %d commands, want two whatever the pool holds", n)
	}

	if report.Unrecorded != 1 {
		t.Errorf("Unrecorded = %d, want the one candidate no record names", report.Unrecorded)
	}

	if len(report.Keys) != 1 {
		t.Fatalf("Keys = %+v, want one", report.Keys)
	}

	got := report.Keys[0]
	if got.Generations != 4 || got.Superseded != 3 || got.Fresh != 1 || got.Held != 1 {
		t.Errorf("key = %+v, want 4 generations, 3 superseded, 1 fresh and 1 held", got)
	}
}

// WHY A SUPERSEDED GENERATION IS KEPT is the index's reason first, then this host's
// mapping, then the clone that reads it; one rbd cannot answer about is could-not-tell.
func TestSupersededReasonsNameWhatKeepsEachGeneration(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)

	f := newCacheFake()
	const key = "acme/api/go"
	current := expiredGeneration(now, 'a')
	fresh := expiredGeneration(now, 'b')
	held := expiredGeneration(twoHours, 'c')
	mapped := expiredGeneration(twoHours, 'd')
	cloned := expiredGeneration(twoHours, 'e')
	free := expiredGeneration(twoHours, '0')
	unread := expiredGeneration(twoHours, '1')

	c := candidateClient(t, f)
	c.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		snap := slices.Contains(args, "snap") && slices.Contains(args, "ls")
		switch {
		case snap && slices.Contains(args, unread):
			return nil, errors.New("rbd did not answer: context deadline exceeded")
		case snap:
			return []byte(`[{"id":7,"name":"x"}]`), nil
		case slices.Contains(args, "children") && slices.Contains(args, cloned):
			return []byte(`[{"pool":"billet-cache","image":"cache-v-1-writer","trash":true}]`), nil
		case slices.Contains(args, "children"):
			return []byte(`[]`), nil
		}

		return f.run(ctx, bin, args)
	}

	for _, handle := range []string{current, fresh, held, mapped, cloned, free, unread} {
		f.addVolume(handle)
	}
	f.mappings["/dev/rbd3"] = mapped

	record := func(k, handle string, usedAt time.Time) cachePointer {
		return cachePointer{Key: k, Generation: "gen-" + handle, Handle: handle, UsedAt: usedAt}
	}
	setIndexRecord(t, f, c, pointerKey(key), record(key, current, now))
	for handle, at := range map[string]time.Time{current: now, fresh: now.Add(-time.Minute), held: twoHours,
		mapped: twoHours, cloned: twoHours, free: twoHours, unread: twoHours} {
		setIndexRecord(t, f, c, generationKey(key, "gen-"+handle), record(key, handle, at))
	}
	setIndexRecord(t, f, c, generationKey("acme/api/other", "gen-x"), record("acme/api/other", "billet-cache/x",
		twoHours))

	// TWO GENERATIONS ANOTHER KEY KEEPS, AS EVICTION ASKS EVERY KEY: one that key's current
	// generation, the other recorded by a key with no pointer.
	shared := expiredGeneration(twoHours, '2')
	unpointed := expiredGeneration(twoHours, '3')
	for _, handle := range []string{shared, unpointed} {
		f.addVolume(handle)
		setIndexRecord(t, f, c, generationKey(key, "gen-"+handle), record(key, handle, twoHours))
	}
	setIndexRecord(t, f, c, pointerKey("acme/api/web"), record("acme/api/web", shared, now))
	setIndexRecord(t, f, c, generationKey("acme/api/gone", "gen-"+unpointed), record("acme/api/gone", unpointed,
		twoHours))

	active, err := json.Marshal(cacheActive{Key: key, Handle: held, Expires: now.Add(time.Hour)})
	if err != nil {
		t.Fatalf("encode active record: %v", err)
	}
	f.metadata[c.cacheIndex()][activeKey("lease-1")] = string(active)

	reasons, err := c.SupersededReasons(t.Context(), key)
	if err != nil {
		t.Fatalf("SupersededReasons: %v", err)
	}

	got := map[string]GenerationReason{}
	for _, r := range reasons {
		got[r.Handle] = r
	}

	want := map[string]SupersededReason{
		fresh: ReasonFresh, held: ReasonHeld, mapped: ReasonMapped, cloned: ReasonClone, free: ReasonSweep,
		unread: ReasonUnread, shared: ReasonOtherKey, unpointed: ReasonOtherKey,
	}
	if len(got) != len(want) {
		t.Errorf("SupersededReasons = %+v, want one reason for each superseded generation alone", reasons)
	}

	for handle, reason := range want {
		if got[handle].Reason != reason {
			t.Errorf("%s: %q, want %q", handle, got[handle].Reason, reason)
		}
	}

	if d := got[cloned].Detail; d != "cache-v-1-writer (in the trash)" {
		t.Errorf("the clone's detail = %q, want the writer and that it is in the trash", d)
	}

	if _, ok := got[current]; ok {
		t.Error("SupersededReasons explained the key's current generation")
	}
}

// THE FULL PASS TAKES AN ABANDONED CANDIDATE TOO, an hour after it was made, not after
// the retention it judges an unrecorded generation by.
func TestTheFullPassTakesAnAbandonedCandidateAfterTheHour(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	twoHours := now.Add(-2 * time.Hour)

	f := newCacheFake()
	c := candidateClient(t, f)
	f.freshVolume(now)

	abandoned := expiredGeneration(twoHours, 'a')
	addCandidate(f, abandoned, candidateOwner, twoHours, twoHours)

	if err := c.Evict(t.Context(), 7*24*time.Hour); err != nil {
		t.Fatalf("Evict: %v", err)
	}

	if f.images[abandoned] || !f.ranWith("rm", abandoned) {
		t.Error("the full pass kept a candidate abandoned on this node over an hour ago")
	}
}

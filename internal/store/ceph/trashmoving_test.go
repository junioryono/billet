package ceph

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// A TRASH ENTRY WHOSE MOVE WAS INTERRUPTED IS FINISHED AND DELETED. librbd refuses
// to remove an entry still marked moving, so one cache volume on ubuntu-01 was
// refused on every purge from 2026-11-08 to 2026-11-09, and every sweep reported
// it; asked to move the name the pool no longer holds, librbd completes the move.
func TestAnInterruptedTrashMoveIsFinishedAndDeleted(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	f.trashMoving = map[string]bool{"id-moving": true}
	f.trash["id-moving"] = "cache-v-1794148981-5ffb13c7646acb490f1ceff2"
	c := cacheClient(t, f)

	purged, err := c.PurgeTrash(t.Context())
	if err != nil || purged != 1 {
		t.Fatalf("PurgeTrash = %d, %v; want the interrupted move finished and deleted", purged, err)
	}
	if _, ok := f.trash["id-moving"]; ok {
		t.Fatal("the entry is still in the trash")
	}
	if f.countCalls("trash", "mv", "billet-cache/cache-v-1794148981-5ffb13c7646acb490f1ceff2") != 1 {
		t.Fatal("the interrupted move was not resumed by its name")
	}
}

// A MOVE INTERRUPTED BEFORE IT TOOK THE NAME OUT OF THE DIRECTORY IS FINISHED TOO:
// the name still resolves, to the entry's own id, and `trash mv` of it completes the
// move (measured 2026-11-15, Ceph 20.2.0, the state a timed-out move left on
// ubuntu-01 that day).
func TestAMoveInterruptedWithItsNameStillResolvingIsFinishedAndDeleted(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	f.trashMoving = map[string]bool{"id-moving": true}
	f.trash["id-moving"] = "cache-v-1794735511-4d4ec80bdc783ac3265dffbc"
	f.images["billet-cache/cache-v-1794735511-4d4ec80bdc783ac3265dffbc"] = true
	f.imageIDs = map[string]string{"billet-cache/cache-v-1794735511-4d4ec80bdc783ac3265dffbc": "id-moving"}
	c := cacheClient(t, f)

	purged, err := c.PurgeTrash(t.Context())
	if err != nil || purged != 1 {
		t.Fatalf("PurgeTrash = %d, %v; want the interrupted move finished and deleted", purged, err)
	}
	if _, ok := f.trash["id-moving"]; ok || f.images["billet-cache/cache-v-1794735511-4d4ec80bdc783ac3265dffbc"] {
		t.Fatal("the entry or its name is still there")
	}
}

// NOT WHILE THE POOL HOLDS THE NAME FOR ANOTHER IMAGE, or cannot say which: moving
// it would move that live image into the trash. The entry is left and said, and the
// live image is untouched.
func TestAnInterruptedMoveIsNotResumedWhileThePoolHoldsTheName(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		ids  map[string]string
		said string
	}{
		"another image": {
			ids:  map[string]string{"billet-cache/cache-v-1794148981-5ffb13c7646acb490f1ceff2": "id-other"},
			said: "still in the pool as another image",
		},
		"an image whose id rbd does not say": {said: "could not tell which image"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newCacheFake()
			f.trashMoving = map[string]bool{"id-moving": true}
			f.trash["id-moving"] = "cache-v-1794148981-5ffb13c7646acb490f1ceff2"
			f.images["billet-cache/cache-v-1794148981-5ffb13c7646acb490f1ceff2"] = true
			f.imageIDs = tc.ids
			c := cacheClient(t, f)

			_, err := c.PurgeTrash(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.said) {
				t.Fatalf("PurgeTrash = %v, want the live name refused: %s", err, tc.said)
			}
			if !f.images["billet-cache/cache-v-1794148981-5ffb13c7646acb490f1ceff2"] ||
				f.countCalls("trash", "mv") != 0 {
				t.Fatal("a live image of the same name was moved into the trash")
			}
		})
	}
}

// NOR WHEN THE POOL CANNOT SAY: could-not-tell finishes nothing.
func TestAnInterruptedMoveIsNotResumedWhenThePoolCannotSay(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	f.trashMoving = map[string]bool{"id-moving": true}
	f.trash["id-moving"] = "cache-v-1794148981-5ffb13c7646acb490f1ceff2"
	f.infoFailures = map[string]error{
		"billet-cache/cache-v-1794148981-5ffb13c7646acb490f1ceff2": errors.New("rbd: (110) Connection timed out"),
	}
	c := cacheClient(t, f)

	_, err := c.PurgeTrash(t.Context())
	if err == nil || !strings.Contains(err.Error(), "could not tell") {
		t.Fatalf("PurgeTrash = %v, want could-not-tell", err)
	}
	if f.countCalls("trash", "mv") != 0 || !f.trashMoving["id-moving"] {
		t.Fatal("an interrupted move was resumed without proof the name is gone")
	}
}

// NOR A ROOT DISK, whose name a relaunch of its lease makes again: one made
// between the proof and the move would be the image moved. It is reported for
// an operator and left.
func TestAnInterruptedMoveOfARootDiskIsLeftForAnOperator(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	f.trashMoving = map[string]bool{"id-root": true}
	f.trash["id-root"] = "billet-4fc7f2a3a051509bfbe20e13aea94144"
	c := cacheClient(t, f)

	_, err := c.PurgeTrash(t.Context())
	if err == nil || !strings.Contains(err.Error(), "left for an operator") {
		t.Fatalf("PurgeTrash = %v, want the root disk left for an operator", err)
	}
	if f.countCalls("trash", "mv") != 0 || f.countCalls("info") != 0 || !f.trashMoving["id-root"] {
		t.Fatal("a root disk's interrupted move was resumed")
	}
}

// A RESUME THAT FINDS NOTHING TO FINISH IS NOT A DELETION: the entry stays, and
// the pass says it could not delete it rather than counting it gone.
func TestAResumeThatFindsNothingIsNotCountedAsDeleted(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	f.trashMoving = map[string]bool{"id-moving": true}
	// THE ENTRY'S NAME IS NOT THE ONE ITS MOVE WAS FOR, so `trash mv` of the name
	// finds no move to finish and answers ENOENT.
	f.trash["id-moving"] = "cache-v-1794148981-5ffb13c7646acb490f1ceff2"
	f.trashFailures = map[string]error{}
	c := cacheClient(t, f)
	delete(f.trashMoving, "id-moving")
	f.trashFailures["billet-cache/id-moving"] = errorf117()

	purged, err := c.PurgeTrash(t.Context())
	if purged != 0 || err == nil {
		t.Fatalf("PurgeTrash = %d, %v; want nothing counted and the failure said", purged, err)
	}
	if _, ok := f.trash["id-moving"]; !ok {
		t.Fatal("the entry left the trash")
	}
}

// AND ONE THAT CANNOT BE FINISHED IS HELD, as an entry a child holds is: the next
// pass inside the recheck does not ask the pool about it again.
func TestAnInterruptedMoveThatCannotBeFinishedIsHeld(t *testing.T) {
	t.Parallel()

	// REFUSED AS MOVING, and the move of its name finds nothing to finish.
	f := newCacheFake()
	f.trash["id-moving"] = "cache-v-1794148981-5ffb13c7646acb490f1ceff2"
	f.trashFailures = map[string]error{"billet-cache/id-moving": errorf117()}
	c := cacheClient(t, f)

	for pass := range 2 {
		if _, err := c.PurgeTrash(t.Context()); err == nil && pass == 0 {
			t.Fatal("the first pass did not say the move could not be finished")
		}
	}
	if got := f.countCalls("trash", "mv", "billet-cache/cache-v-1794148981-5ffb13c7646acb490f1ceff2"); got != 1 {
		t.Fatalf("the move was tried %d times over two passes, want once", got)
	}
}

// errorf117 is librbd's refusal of an entry still marked moving, as the runner
// reported ubuntu-01's rbd on 2026-11-15: exit 117 with the last line rbd printed,
// its progress line, and not librbd's words, which came on an earlier line.
func errorf117() error {
	return fmt.Errorf("exit status 117: %w", cacheExitError{
		code: 117, message: "Removing image: 0% complete...failed.",
	})
}

// NOR AN IMAGE BILLET DID NOT NAME, which the purge never asks about at all.
func TestAnInterruptedMoveOfAnotherNameIsLeftAlone(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	f.trashMoving = map[string]bool{"id-theirs": true}
	f.trash["id-theirs"] = "somebody-elses-image"
	c := cacheClient(t, f)

	if _, err := c.PurgeTrash(t.Context()); err != nil {
		t.Fatalf("PurgeTrash = %v", err)
	}
	if f.countCalls("trash", "mv") != 0 || f.countCalls("trash", "rm") != 0 {
		t.Fatal("an image billet did not name was touched")
	}
}

// AN ORIGIN'S INTERRUPTED MOVE IS FINISHED, because its name carries a random
// suffix and no release or launch makes it again, as a cache volume's does not;
// the node's own listing of its origins no longer finds a name a move took out of
// the directory, so nothing else would.
func TestAnInterruptedMoveOfAnOriginIsFinishedAndDeleted(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	f.trashMoving = map[string]bool{"id-origin": true}
	f.trash["id-origin"] = "billet-origin-0123456789abcdef-0123456789abcdef01234567"
	c := cacheClient(t, f)

	purged, err := c.PurgeTrash(t.Context())
	if err != nil || purged != 1 {
		t.Fatalf("PurgeTrash = %d, %v; want the origin's interrupted move finished and deleted", purged, err)
	}
	if f.countCalls("trash", "mv", "billet-cache/billet-origin-0123456789abcdef-0123456789abcdef01234567") != 1 {
		t.Fatal("the origin's interrupted move was not resumed by its name")
	}
}

// A RECLAIMED GOLDEN WHOSE MOVE WAS INTERRUPTED IS FINISHED AND DELETED once nothing
// holds it: a reclaim killed in its `trash mv` would otherwise leave it in the trash
// for good, refused by every purge. Its name is made only by capturing its builder,
// whose build is over once it is reclaimed, so it is finished on the same proof as a
// cache volume's, and not while the pool names another image so.
func TestAnInterruptedMoveOfAReclaimedGoldenIsFinishedAndDeleted(t *testing.T) {
	t.Parallel()

	const golden = "golden-0123456789abcdef0123456789abcdef"

	f := newCacheFake()
	f.trashMoving = map[string]bool{"id-golden": true}
	f.trash["id-golden"] = golden
	c := cacheClient(t, f)

	purged, err := c.PurgeTrash(t.Context())
	if err != nil || purged != 1 {
		t.Fatalf("PurgeTrash = %d, %v; want the golden's interrupted move finished and deleted", purged, err)
	}

	if _, ok := f.trash["id-golden"]; ok || f.countCalls("trash", "mv", "billet-cache/"+golden) != 1 {
		t.Fatal("the golden's interrupted move was not finished by its name and deleted")
	}

	live := newCacheFake()
	live.trashMoving = map[string]bool{"id-golden": true}
	live.trash["id-golden"] = golden
	live.images["billet-cache/"+golden] = true
	live.imageIDs = map[string]string{"billet-cache/" + golden: "id-other"}

	if _, err := cacheClient(t, live).PurgeTrash(t.Context()); err == nil ||
		!strings.Contains(err.Error(), "still in the pool as another image") {
		t.Fatalf("PurgeTrash beside a live golden of the same name = %v, want it refused", err)
	}

	if !live.images["billet-cache/"+golden] || live.countCalls("trash", "mv") != 0 {
		t.Fatal("a live golden of the same name was moved into the trash")
	}

	// NOR WHILE ITS BUILDER'S ROOT DISK IS IN THE POOL: a build launched again under its
	// lease could capture and take the name between the proof and the move.
	relaunched := newCacheFake()
	relaunched.trashMoving = map[string]bool{"id-golden": true}
	relaunched.trash["id-golden"] = golden
	relaunched.images["billet-cache/billet-0123456789abcdef0123456789abcdef"] = true

	if _, err := cacheClient(t, relaunched).PurgeTrash(t.Context()); err == nil ||
		!strings.Contains(err.Error(), "build may publish again") {
		t.Fatalf("PurgeTrash beside the golden's relaunched builder = %v, want the resume refused", err)
	}

	if relaunched.countCalls("trash", "mv") != 0 || !relaunched.trashMoving["id-golden"] {
		t.Fatal("a golden's interrupted move was resumed while its builder's root disk is in the pool")
	}
}

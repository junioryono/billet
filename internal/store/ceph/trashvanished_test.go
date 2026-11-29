package ceph

import (
	"fmt"
	"testing"
)

// AN ENTRY ANOTHER PURGE DELETED FIRST IS GONE, NOT A FAILURE. rbd answers ENOENT
// by its exit status, and the runner reports only its progress line, so the purge
// lists the trash again and counts what it no longer lists (#951): 763 entries on
// the reference node in a week, each failing one pass and gone on the next.
func TestAnEntryAnotherPurgeDeletedFirstIsCountedGone(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)

	f.trash["id-taken"] = "billet-taken"
	f.trash["id-kept"] = "billet-kept"
	f.trashTakenFirst = map[string]bool{"billet-cache/id-taken": true}

	n, err := c.PurgeTrash(t.Context())
	if err != nil {
		t.Fatalf("PurgeTrash = %v, want an entry the trash no longer lists counted gone", err)
	}

	if n != 2 {
		t.Errorf("purged %d, want both entries", n)
	}
}

// AND ONE STILL LISTED IS STILL A FAILURE, reported as before: ENOENT for an entry
// the trash lists proves nothing about it.
func TestAnEntryStillListedAfterENOENTIsReported(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)

	f.trash["id-stuck"] = "billet-stuck"
	f.trashFailures = map[string]error{"billet-cache/id-stuck": fmt.Errorf("exit status 2: %w",
		cacheExitError{code: 2, message: "Removing image: 0% complete...failed."})}

	n, err := c.PurgeTrash(t.Context())
	if err == nil {
		t.Fatalf("an ENOENT for an entry the trash still lists was not reported (purged %d)", n)
	}

	if n != 0 {
		t.Errorf("purged %d, want none", n)
	}
}

// AND A LISTING THAT CANNOT BE READ PROVES NOTHING: the failure is reported.
func TestAnENOENTIsReportedWhenTheTrashCannotBeListedAgain(t *testing.T) {
	t.Parallel()

	f := newCacheFake()
	c := cacheClient(t, f)

	f.trash["id-taken"] = "billet-taken"
	f.trashTakenFirst = map[string]bool{"billet-cache/id-taken": true}
	f.trashListFailsFrom = 2

	n, err := c.PurgeTrash(t.Context())
	if err == nil {
		t.Fatalf("an ENOENT was counted gone without a listing to prove it (purged %d)", n)
	}

	if n != 0 {
		t.Errorf("purged %d, want none", n)
	}

	if f.trashLists != 2 {
		t.Errorf("listed the trash %d times, want the pass's listing and one more", f.trashLists)
	}
}

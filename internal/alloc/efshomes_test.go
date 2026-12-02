package alloc

import (
	"errors"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

func homesAllocator(t *testing.T) *Allocator {
	t.Helper()

	return newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil)
}

func in(r config.UIDRange) EFSUIDRequest { return EFSUIDRequest{Range: r} }

func TestAnOwnersUIDIsGivenOnceAndKept(t *testing.T) {
	t.Parallel()

	a := homesAllocator(t)
	r := config.UIDRange{First: 1000, Last: 1010}

	if _, known, err := a.ReadEFSHomeUID(t.Context(), 42, 7); err != nil || known {
		t.Fatalf("an owner given nothing reads as known=%v, %v", known, err)
	}

	first, err := a.EFSHomeUID(t.Context(), 42, 7, in(r))
	if err != nil || first != 1000 {
		t.Fatalf("the first owner's uid = %d, %v; want the range's first", first, err)
	}

	if got, known, err := a.ReadEFSHomeUID(t.Context(), 42, 7); err != nil || !known || got != first {
		t.Fatalf("the owner's uid reads %d, %v, %v", got, known, err)
	}

	again, err := a.EFSHomeUID(t.Context(), 42, 7, in(r))
	if err != nil || again != first {
		t.Fatalf("asked again = %d, %v; want %d, the owner's own", again, err, first)
	}

	second, err := a.EFSHomeUID(t.Context(), 42, 8, in(r))
	if err != nil || second != 1001 {
		t.Fatalf("the second owner's uid = %d, %v; want 1001", second, err)
	}

	// THE OWNER'S UID IS THEIRS WHATEVER IS ASKED LATER: a range moved, or a uid preferred,
	// gives the owner the uid they hold, never a second one.
	moved, err := a.EFSHomeUID(t.Context(), 42, 7, EFSUIDRequest{Range: config.UIDRange{First: 5000, Last: 6000},
		Prefer: 700000000, InUse: []int64{700000000}})
	if err != nil || moved != first {
		t.Fatalf("after the range moved = %d, %v; want %d", moved, err, first)
	}
}

// THE CHECK'S UID IS NEVER AN OWNER'S, from a range that holds it or as a survivor's;
// a full range refuses with the reason; a widened one gives the next free uid; and a
// narrowed one the lowest free inside it, never one already given.
func TestTheChecksUIDIsNeverAnOwnersAndAFullRangeRefuses(t *testing.T) {
	t.Parallel()

	a := homesAllocator(t)

	// A RANGE CONFIG WOULD REFUSE, starting at the check's uid: the next is given.
	around := config.UIDRange{First: config.EFSCheckUID, Last: config.EFSCheckUID + 5}

	if uid, err := a.EFSHomeUID(t.Context(), 2, 1, in(around)); err != nil || uid != config.EFSCheckUID+1 {
		t.Fatalf("an owner in a range starting at the check's uid = %d, %v; want %d", uid, err,
			config.EFSCheckUID+1)
	}

	if uid, err := a.EFSHomeUID(t.Context(), 2, 2, EFSUIDRequest{Range: around, Prefer: config.EFSCheckUID,
		InUse: []int64{config.EFSCheckUID}}); !errors.Is(err, ErrEFSHomeUIDConflict) {
		t.Fatalf("a survivor forcing the check's uid = %d, %v; want ErrEFSHomeUIDConflict", uid, err)
	}

	r := config.UIDRange{First: 100, Last: 101}

	for _, user := range []int64{1, 2} {
		if _, err := a.EFSHomeUID(t.Context(), 1, user, in(r)); err != nil {
			t.Fatalf("owner %d: %v", user, err)
		}
	}

	if uid, err := a.EFSHomeUID(t.Context(), 1, 3, in(r)); !errors.Is(err, ErrEFSHomeUIDsExhausted) {
		t.Fatalf("a third owner in a full range = %d, %v; want ErrEFSHomeUIDsExhausted", uid, err)
	}

	if uid, err := a.EFSHomeUID(t.Context(), 1, 3, in(config.UIDRange{First: 100, Last: 200})); err != nil ||
		uid != 102 {
		t.Fatalf("a third owner in the widened range = %d, %v; want 102", uid, err)
	}

	if uid, err := a.EFSHomeUID(t.Context(), 1, 4, in(config.UIDRange{First: 99, Last: 101})); err != nil || uid != 99 {
		t.Fatalf("a fourth owner in a range narrowed around given uids = %d, %v; want 99, the one free", uid, err)
	}
}

// WHAT EFS HOLDS IS NEVER GIVEN AGAIN: a uid an access point already forces is skipped, an
// owner whose access point survived is given its uid back, and one another owner holds
// in the ledger refuses rather than shares it.
func TestAUIDEFSHoldsIsNeverGivenToAnotherOwner(t *testing.T) {
	t.Parallel()

	a := homesAllocator(t)
	r := config.UIDRange{First: 1000000100, Last: 1000000110}

	uid, err := a.EFSHomeUID(t.Context(), 1, 1, EFSUIDRequest{Range: r,
		InUse: []int64{1000000100, 1000000101, 1000000103}})
	if err != nil || uid != 1000000102 {
		t.Fatalf("an owner beside uids EFS holds = %d, %v; want 1000000102", uid, err)
	}

	back, err := a.EFSHomeUID(t.Context(), 1, 2, EFSUIDRequest{Range: r, Prefer: 1000000101,
		InUse: []int64{1000000100, 1000000101}})
	if err != nil || back != 1000000101 {
		t.Fatalf("an owner whose access point forces 1000000101 = %d, %v; want it back", back, err)
	}

	for name, req := range map[string]EFSUIDRequest{
		"another owner's":            {Range: r, Prefer: 1000000102, InUse: []int64{1000000102}},
		"root's":                     {Range: r, Prefer: 0 - 1, InUse: []int64{-1}},
		"the guest runner's":         {Range: r, Prefer: 1001, InUse: []int64{1001}},
		"a subordinate id":           {Range: r, Prefer: 200000, InUse: []int64{200000}},
		"two access points'":         {Range: r, Prefer: 1000000105, InUse: []int64{1000000105, 1000000105}},
		"one no access point forces": {Range: r, Prefer: 1000000106},
	} {
		if got, err := a.EFSHomeUID(t.Context(), 1, 3, req); !errors.Is(err, ErrEFSHomeUIDConflict) {
			t.Errorf("an owner preferring %s uid = %d, %v; want ErrEFSHomeUIDConflict", name, got, err)
		}
	}

	if _, known, err := a.ReadEFSHomeUID(t.Context(), 1, 3); err != nil || known {
		t.Errorf("a conflict gave the owner a uid (%v)", err)
	}
}

// TWO OWNERS ASKING AT ONCE ARE NEVER GIVEN ONE UID.
func TestOwnersAskingAtOnceAreGivenUIDsOfTheirOwn(t *testing.T) {
	t.Parallel()

	a := homesAllocator(t)
	r := config.UIDRange{First: 1, Last: 1000}

	const owners = 16

	uids := make([]int64, owners)

	var wg sync.WaitGroup

	for i := range owners {
		wg.Go(func() {
			uid, err := a.EFSHomeUID(t.Context(), 9, int64(i+1), in(r))
			if err != nil {
				t.Errorf("owner %d: %v", i+1, err)
			}

			uids[i] = uid
		})
	}

	wg.Wait()

	seen := map[int64]bool{}

	for i, uid := range uids {
		if uid == 0 || seen[uid] {
			t.Fatalf("owner %d was given %d, which is none or another's: %v", i+1, uid, uids)
		}

		seen[uid] = true
	}
}

func TestAnUnownedOrAnEmptyRangeIsRefused(t *testing.T) {
	t.Parallel()

	a := homesAllocator(t)

	for name, call := range map[string]func() error{
		"no org": func() error {
			_, err := a.EFSHomeUID(t.Context(), 0, 1, in(config.DefaultEFSHomeUIDs))

			return err
		},
		"no user": func() error {
			_, err := a.EFSHomeUID(t.Context(), 1, -1, in(config.DefaultEFSHomeUIDs))

			return err
		},
		"empty range": func() error {
			_, err := a.EFSHomeUID(t.Context(), 1, 1, in(config.UIDRange{First: 6, Last: 5}))

			return err
		},
		"root": func() error {
			_, err := a.EFSHomeUID(t.Context(), 1, 1, in(config.UIDRange{First: 0, Last: 5}))

			return err
		},
	} {
		if err := call(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// WHETHER THE LEDGER GIVES A UID TO ANY OWNER is read from the ledger, for the uid asked.
func TestWhetherAUIDIsGivenIsRead(t *testing.T) {
	t.Parallel()

	a := homesAllocator(t)

	uid, err := a.EFSHomeUID(t.Context(), 4, 2, in(config.UIDRange{First: 1000000000, Last: 1000000010}))
	if err != nil {
		t.Fatal(err)
	}

	if given, err := a.EFSHomeUIDGiven(t.Context(), uid); err != nil || !given {
		t.Errorf("uid %d, given to an owner, reads as given %v (%v)", uid, given, err)
	}

	if given, err := a.EFSHomeUIDGiven(t.Context(), uid+1); err != nil || given {
		t.Errorf("uid %d, given to nobody, reads as given %v (%v)", uid+1, given, err)
	}
}

func TestAnAccessPointIsRecordedPerFileSystem(t *testing.T) {
	t.Parallel()

	a := homesAllocator(t)

	if _, found, err := a.ReadEFSHomeAccessPoint(t.Context(), "fs-1", 42, 7); err != nil || found {
		t.Fatalf("before any record: found=%v, %v", found, err)
	}

	ap := EFSHomeAccessPoint{ID: "fsap-1", ARN: "arn:aws:elasticfilesystem:us-west-2:1:access-point/fsap-1"}
	if err := a.RecordEFSHomeAccessPoint(t.Context(), "fs-1", 42, 7, ap); err != nil {
		t.Fatalf("Record: %v", err)
	}

	got, found, err := a.ReadEFSHomeAccessPoint(t.Context(), "fs-1", 42, 7)
	if err != nil || !found || got != ap {
		t.Fatalf("read back %+v found=%v, %v", got, found, err)
	}

	if _, found, err := a.ReadEFSHomeAccessPoint(t.Context(), "fs-2", 42, 7); err != nil || found {
		t.Errorf("another file system read the owner's access point: found=%v, %v", found, err)
	}

	replaced := EFSHomeAccessPoint{ID: "fsap-2", ARN: "arn:aws:elasticfilesystem:us-west-2:1:access-point/fsap-2"}
	if err := a.RecordEFSHomeAccessPoint(t.Context(), "fs-1", 42, 7, replaced); err != nil {
		t.Fatalf("Record again: %v", err)
	}

	if got, _, err := a.ReadEFSHomeAccessPoint(t.Context(), "fs-1", 42, 7); err != nil || got != replaced {
		t.Errorf("a record made again is %+v (%v), not %+v", got, err, replaced)
	}

	if err := a.RecordEFSHomeAccessPoint(t.Context(), "fs-1", 42, 8, EFSHomeAccessPoint{ID: "fsap-2",
		ARN: "x"}); err == nil {
		t.Error("one access point was recorded as two owners' homes")
	}
}

package alloc

import (
	"errors"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

func TestAnOwnersUIDIsGivenOnceAndKept(t *testing.T) {
	t.Parallel()

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil)
	r := config.UIDRange{First: 1000, Last: 1010}

	first, err := a.EFSHomeUID(t.Context(), 42, 7, r)
	if err != nil || first != 1000 {
		t.Fatalf("the first owner's uid = %d, %v; want the range's first", first, err)
	}

	again, err := a.EFSHomeUID(t.Context(), 42, 7, r)
	if err != nil || again != first {
		t.Fatalf("asked again = %d, %v; want %d, the owner's own", again, err, first)
	}

	second, err := a.EFSHomeUID(t.Context(), 42, 8, r)
	if err != nil || second != 1001 {
		t.Fatalf("the second owner's uid = %d, %v; want 1001", second, err)
	}

	// THE OWNER'S UID IS THEIRS WHATEVER RANGE IS ASKED LATER: a range moved above it
	// gives the owner the uid they hold, never a second one.
	moved, err := a.EFSHomeUID(t.Context(), 42, 7, config.UIDRange{First: 5000, Last: 6000})
	if err != nil || moved != first {
		t.Fatalf("after the range moved = %d, %v; want %d", moved, err, first)
	}
}

// THE CHECK'S UID IS ALLOCATED AND RECORDED LIKE AN OWNER'S, so no owner is ever given it
// whatever the range becomes, widened or narrowed; and a full range refuses with the
// reason.
func TestTheChecksUIDIsNeverAnOwnersAndAFullRangeRefuses(t *testing.T) {
	t.Parallel()

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil)
	r := config.UIDRange{First: 100, Last: 102}

	check, err := a.EFSCheckUID(t.Context(), r)
	if err != nil || check != 100 {
		t.Fatalf("the check's uid = %d, %v", check, err)
	}

	if again, err := a.EFSCheckUID(t.Context(), config.UIDRange{First: 500, Last: 600}); err != nil || again != check {
		t.Fatalf("the check's uid asked again in another range = %d, %v; want %d", again, err, check)
	}

	for _, user := range []int64{1, 2} {
		uid, err := a.EFSHomeUID(t.Context(), 1, user, r)
		if err != nil || uid == check {
			t.Fatalf("owner %d = %d, %v; want a uid that is not the check's", user, uid, err)
		}
	}

	if uid, err := a.EFSHomeUID(t.Context(), 1, 3, r); !errors.Is(err, ErrEFSHomeUIDsExhausted) {
		t.Fatalf("a third owner in a full range = %d, %v; want ErrEFSHomeUIDsExhausted", uid, err)
	}

	// WIDENED, the range gives the next uid above every one given, never the check's.
	if uid, err := a.EFSHomeUID(t.Context(), 1, 3, config.UIDRange{First: 100, Last: 200}); err != nil || uid != 103 {
		t.Fatalf("a third owner in the widened range = %d, %v; want 103", uid, err)
	}

	// NARROWED to below what was given, a new owner is never given one already given.
	if uid, err := a.EFSHomeUID(t.Context(), 1, 4, config.UIDRange{First: 99, Last: 101}); err == nil {
		t.Fatalf("a narrowed range gave owner 4 uid %d, which is another's", uid)
	}
}

// TWO OWNERS ASKING AT ONCE ARE NEVER GIVEN ONE UID.
func TestOwnersAskingAtOnceAreGivenUIDsOfTheirOwn(t *testing.T) {
	t.Parallel()

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil)
	r := config.UIDRange{First: 1, Last: 1000}

	const owners = 16

	uids := make([]int64, owners)

	var wg sync.WaitGroup

	for i := range owners {
		wg.Go(func() {
			uid, err := a.EFSHomeUID(t.Context(), 9, int64(i+1), r)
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

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil)

	for name, call := range map[string]func() error{
		"no org":  func() error { _, err := a.EFSHomeUID(t.Context(), 0, 1, config.DefaultEFSHomeUIDs); return err },
		"no user": func() error { _, err := a.EFSHomeUID(t.Context(), 1, -1, config.DefaultEFSHomeUIDs); return err },
		"empty range": func() error {
			_, err := a.EFSHomeUID(t.Context(), 1, 1, config.UIDRange{First: 5, Last: 5})
			return err
		},
		"root": func() error {
			_, err := a.EFSHomeUID(t.Context(), 1, 1, config.UIDRange{First: 0, Last: 5})
			return err
		},
	} {
		if err := call(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAnAccessPointIsRecordedPerFileSystem(t *testing.T) {
	t.Parallel()

	a := newBareAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil)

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

	if got, _, _ := a.ReadEFSHomeAccessPoint(t.Context(), "fs-1", 42, 7); got != replaced {
		t.Errorf("a record made again is %+v, not %+v", got, replaced)
	}

	if err := a.RecordEFSHomeAccessPoint(t.Context(), "fs-1", 42, 8, EFSHomeAccessPoint{ID: "fsap-2", ARN: "x"}); err == nil {
		t.Error("one access point was recorded as two owners' homes")
	}
}

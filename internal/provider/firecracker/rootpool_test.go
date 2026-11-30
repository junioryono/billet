package firecracker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/lease"
)

// A GUEST WHOSE ROOT DISK IS MARKED IS NAMED, WITH THE ROOT-POOL-FULL REASON; ONE
// STILL RUNNING poolStopRepeat LATER IS NAMED AGAIN, SO A NOTICE THE NODE COULD NOT
// ACT ON IS NEVER LOST; AN UNMARKED GUEST IS NEVER NAMED; A GUEST NO LONGER LISTED IS
// FORGOTTEN.
func TestAMarkedGuestIsNamedUntilItIsGone(t *testing.T) {
	t.Parallel()

	var s poolStops
	a, b, c := &Instance{ID: "ia", Name: "billet-a"}, &Instance{ID: "ib", Name: "billet-b"}, &Instance{ID: "ic", Name: "billet-c"}
	lost := []string{"billet-a", "billet-b"}
	now := time.Unix(1_800_000_000, 0)

	var named []string
	for range 4 {
		if n := s.next([]*Instance{a, b, c}, lost, now); n != nil {
			if n.Reason != lease.RootPoolFullReason || n.Action != "root-pool-full" {
				t.Errorf("a notice for %s carried %+v", n.InstanceID, n)
			}

			named = append(named, n.InstanceID)
		}
	}

	if len(named) != 2 || named[0] != "ia" || named[1] != "ib" {
		t.Fatalf("the marked guests were named %v, want each once within the repeat", named)
	}

	if n := s.next([]*Instance{a, b, c}, lost, now.Add(poolStopRepeat)); n == nil || n.InstanceID != "ia" {
		t.Errorf("a marked guest still running after the repeat was not named again: %+v", n)
	}

	if n := s.next([]*Instance{c}, lost, now.Add(2*poolStopRepeat)); n != nil {
		t.Errorf("an unmarked guest was named: %+v", n)
	}

	if n := s.next([]*Instance{a}, lost, now.Add(2*poolStopRepeat)); n == nil || n.InstanceID != "ia" {
		t.Errorf("a guest listed again after it went was not named at once: %+v", n)
	}
}

// markedDisk is a root disk whose pool has marked some disks.
type markedDisk struct {
	RootDisk
	lost []string
	err  error
	asks int
}

func (d *markedDisk) LostWrites(context.Context) ([]string, error) {
	d.asks++

	return d.lost, d.err
}

// THE PROVIDER NAMES A MARKED GUEST IT LISTS; IT WAITS WHILE NOTHING IS MARKED; A
// DISK WITH NO POOL NEVER ANSWERS; A DISK OR A LISTING THAT FAILS IS AN ERROR.
func TestNextInterruptionNamesTheMarkedGuests(t *testing.T) {
	poll := poolFullPoll
	poolFullPoll = 10 * time.Millisecond
	t.Cleanup(func() { poolFullPoll = poll })

	listed := []*Instance{{ID: "ia", Name: "billet-a"}, {ID: "ib", Name: "billet-b"}}
	list := func(context.Context) ([]*Instance, error) { return listed, nil }

	marked := &Provider{disk: &markedDisk{lost: []string{"billet-b"}}, listForStops: list}
	if n, err := marked.NextInterruption(t.Context()); err != nil || n == nil || n.InstanceID != "ib" {
		t.Errorf("a marked guest was answered %+v, %v", n, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()

	clean := &markedDisk{}
	if n, err := (&Provider{disk: clean, listForStops: list}).NextInterruption(ctx); n != nil ||
		!errors.Is(err, context.DeadlineExceeded) || clean.asks < 2 {
		t.Errorf("a pool with nothing marked answered %+v, %v after %d asks", n, err, clean.asks)
	}

	ctx, cancel = context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()

	if n, err := (&Provider{disk: noWatcherDisk{}}).NextInterruption(ctx); n != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a disk with no pool answered %+v, %v", n, err)
	}

	if n, err := (&Provider{disk: &markedDisk{err: errors.New("dmsetup: timed out")}, listForStops: list}).
		NextInterruption(t.Context()); n != nil || err == nil {
		t.Errorf("a pool that cannot be read answered %+v, %v", n, err)
	}

	failing := func(context.Context) ([]*Instance, error) { return nil, errors.New("jails unreadable") }
	if n, err := (&Provider{disk: &markedDisk{lost: []string{"billet-a"}}, listForStops: failing}).
		NextInterruption(t.Context()); n != nil || err == nil {
		t.Errorf("a listing that failed answered %+v, %v", n, err)
	}
}

// noWatcherDisk is a root disk without a pool.
type noWatcherDisk struct{ RootDisk }

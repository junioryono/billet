package firecracker

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/lease"
	"github.com/junioryono/billet/internal/provider"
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
		if n := s.next([]*Instance{a, b, c}, lost, nil, now); n != nil {
			if n.Reason != lease.RootPoolFullReason || n.Action != "root-pool-full" {
				t.Errorf("a notice for %s carried %+v", n.InstanceID, n)
			}

			named = append(named, n.InstanceID)
		}
	}

	if len(named) != 2 || named[0] != "ia" || named[1] != "ib" {
		t.Fatalf("the marked guests were named %v, want each once within the repeat", named)
	}

	if n := s.next([]*Instance{a, b, c}, lost, nil, now.Add(poolStopRepeat)); n == nil || n.InstanceID != "ia" {
		t.Errorf("a marked guest still running after the repeat was not named again: %+v", n)
	}

	if n := s.next([]*Instance{c}, lost, nil, now.Add(2*poolStopRepeat)); n != nil {
		t.Errorf("an unmarked guest was named: %+v", n)
	}

	if n := s.next([]*Instance{a}, lost, nil, now.Add(2*poolStopRepeat)); n == nil || n.InstanceID != "ia" {
		t.Errorf("a guest listed again after it went was not named at once: %+v", n)
	}
}

// A CI JOB WHOSE RULES COULD NOT BE PUT BACK IS NAMED WITH ITS OWN REASON (#1450), AFTER A FULL POOL'S,
// AND AGAIN WHILE IT RUNS; ONE THE EGRESS HOST DOES NOT NAME IS NEVER NAMED.
func TestAGuestOwedAnEndForItsRulesIsNamed(t *testing.T) {
	t.Parallel()

	var s poolStops
	a, b, c := &Instance{ID: "ia", Name: "billet-a"}, &Instance{ID: "ib", Name: "billet-b"}, &Instance{ID: "ic", Name: "billet-c"}
	now := time.Unix(1_800_000_000, 0)

	n := s.next([]*Instance{a, b, c}, []string{"billet-a"}, []string{"billet-b"}, now)
	if n == nil || n.InstanceID != "ia" || n.Reason != lease.RootPoolFullReason {
		t.Fatalf("first = %+v, want the full pool's guest", n)
	}

	n = s.next([]*Instance{a, b, c}, []string{"billet-a"}, []string{"billet-b"}, now)
	if n == nil || n.InstanceID != "ib" || n.Reason != lease.EgressUnrestoredReason || n.Action != "egress-unrestored" {
		t.Fatalf("second = %+v, want the guest whose rules could not be put back, under its own reason", n)
	}

	if n := s.next([]*Instance{a, b, c}, nil, []string{"billet-b"}, now); n != nil {
		t.Fatalf("named again within the repeat: %+v", n)
	}

	if n := s.next([]*Instance{a, b, c}, nil, []string{"billet-b"}, now.Add(poolStopRepeat)); n == nil ||
		n.InstanceID != "ib" {
		t.Fatalf("a guest still running after the repeat was not named again: %+v", n)
	}

	if n := s.next([]*Instance{c}, nil, []string{"billet-b"}, now.Add(3*poolStopRepeat)); n != nil {
		t.Fatalf("a guest nothing owes an end was named: %+v", n)
	}
}

// A PROVIDER WITH NO POOL STILL NAMES THE GUESTS ITS EGRESS HOST OWES AN END (#1450): a node whose root
// disks are Ceph's has no space watcher, and once waited for ever.
func TestNextInterruptionNamesAGuestOwedAnEndWithNoPool(t *testing.T) {
	poll := poolFullPoll
	poolFullPoll = 10 * time.Millisecond
	t.Cleanup(func() { poolFullPoll = poll })

	listed := []*Instance{{ID: "ia", Name: "billet-a"}, {ID: "ib", Name: "billet-b"}}
	list := func(context.Context) ([]*Instance, error) { return listed, nil }

	var asks int

	p := &Provider{disk: noWatcherDisk{}, listForStops: list, findForStops: finder(list), endingForStops: func() []string {
		asks++
		if asks < 3 {
			return nil
		}

		return []string{"billet-b"}
	}}

	n, err := p.NextInterruption(t.Context())
	if err != nil || n == nil || n.InstanceID != "ib" || n.Reason != lease.EgressUnrestoredReason {
		t.Fatalf("a guest owed an end was answered %+v, %v", n, err)
	}

	if asks < 3 {
		t.Fatalf("asked %d times, want it asked again while nothing was owed", asks)
	}

	// A POOL BESIDE IT ASKS IT TOO, AND ONE THAT CANNOT BE READ KEEPS NOTHING FROM IT.
	for _, disk := range []*markedDisk{{}, {err: errors.New("dmsetup: timed out")}} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)

		n, err := (&Provider{disk: disk, listForStops: list, findForStops: finder(list), endingForStops: func() []string {
			return []string{"billet-a"}
		}}).NextInterruption(ctx)

		cancel()

		if err != nil || n == nil || n.InstanceID != "ia" || n.Reason != lease.EgressUnrestoredReason {
			t.Errorf("a pool answering %v with an end owed answered %+v, %v", disk.err, n, err)
		}
	}
}

// markedDisk is a root disk whose pool has marked some disks.
type markedDisk struct {
	RootDisk
	lost []string
	err  error
	asks atomic.Int32
}

func (d *markedDisk) LostWrites(context.Context) ([]string, error) {
	d.asks.Add(1)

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
		!errors.Is(err, context.DeadlineExceeded) || clean.asks.Load() < 2 {
		t.Errorf("a pool with nothing marked answered %+v, %v after %d asks", n, err, clean.asks.Load())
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

// waitingDisk is a root disk whose pool's read waits, as a read waiting on its lock does, until the
// test lets it go; entered is closed once a read has begun.
type waitingDisk struct {
	RootDisk
	entered, release chan struct{}
	once             *sync.Once
}

func (d waitingDisk) LostWrites(context.Context) ([]string, error) {
	d.once.Do(func() { close(d.entered) })
	<-d.release

	return nil, errors.New("the pool's lock was let go")
}

// AN END OWED WHILE A POOL'S READ WAITS IS NAMED AT THE NEXT POLL (#1450): one waiting minutes on its
// lock would otherwise let the job finish first.
func TestAnOwedEndIsNotHeldBehindAPoolsRead(t *testing.T) {
	poll := poolFullPoll
	poolFullPoll = 10 * time.Millisecond
	t.Cleanup(func() { poolFullPoll = poll })

	list := func(context.Context) ([]*Instance, error) { return []*Instance{{ID: "ia", Name: "billet-a"}}, nil }

	disk := waitingDisk{entered: make(chan struct{}), release: make(chan struct{}), once: &sync.Once{}}
	t.Cleanup(func() { close(disk.release) })

	type answer struct {
		n   *provider.InterruptionNotice
		err error
	}

	got := make(chan answer, 1)

	go func() {
		// OWED ONLY ONCE THE POOL'S READ HAS BEGUN.
		n, err := (&Provider{disk: disk, listForStops: list, findForStops: finder(list), endingForStops: func() []string {
			select {
			case <-disk.entered:
				return []string{"billet-a"}
			default:
				return nil
			}
		}}).NextInterruption(t.Context())
		got <- answer{n, err}
	}()

	// A FAILURE GUARD, never the condition: the read never returns until the test ends.
	select {
	case a := <-got:
		if a.err != nil || a.n == nil || a.n.InstanceID != "ia" {
			t.Fatalf("an owed end behind a waiting pool was answered %+v, %v", a.n, a.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("an owed end waited behind a pool's read")
	}
}

// finder is Find over what list answers, as the provider's own Find answers one name.
func finder(list func(context.Context) ([]*Instance, error)) func(context.Context, string) (*Instance, bool, error) {
	return func(ctx context.Context, name string) (*Instance, bool, error) {
		instances, err := list(ctx)
		if err != nil {
			return nil, false, err
		}

		for _, inst := range instances {
			if inst.Name == name {
				return inst, true, nil
			}
		}

		return nil, false, nil
	}
}

// AN OWED END IS FOUND BY ITS OWN NAME, AND ONE THAT CANNOT BE FOUND KEEPS NO OTHER BACK (#1450): the
// provider's List takes every jail, and one that cannot be read would hold every stop.
func TestAnOwedEndIsFoundByItsName(t *testing.T) {
	t.Parallel()

	find := func(_ context.Context, name string) (*Instance, bool, error) {
		if name == "billet-a" {
			return nil, false, errors.New("its jail cannot be read")
		}

		return &Instance{ID: "i" + strings.TrimPrefix(name, "billet-"), Name: name}, true, nil
	}

	p := &Provider{disk: noWatcherDisk{}, findForStops: find, endingForStops: func() []string {
		return []string{"billet-a", "billet-b"}
	}, listForStops: func(context.Context) ([]*Instance, error) {
		return nil, errors.New("a jail nothing owes an end cannot be read")
	}}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	n, err := p.NextInterruption(ctx)
	if err != nil || n == nil || n.InstanceID != "ib" {
		t.Fatalf("answered %+v, %v, want the owed end that could be found", n, err)
	}
}

// ONE POOL READ AT A TIME, ACROSS CALLS (#1450): a read a call left waiting on its lock is the next
// call's, never begun again beside it.
func TestAPoolReadIsNeverBegunBesideOneInFlight(t *testing.T) {
	poll := poolFullPoll
	poolFullPoll = 10 * time.Millisecond
	t.Cleanup(func() { poolFullPoll = poll })

	var reads atomic.Int32

	release := make(chan struct{})
	disk := countingDisk{reads: &reads, release: release}

	// OWED AT EVERY CALL'S SECOND POLL ONLY, so each call reaches the pool's read before it answers.
	var polls atomic.Int32

	p := &Provider{disk: disk, findForStops: func(_ context.Context, name string) (*Instance, bool, error) {
		return &Instance{ID: "i-" + name, Name: name}, true, nil
	}, endingForStops: func() []string {
		if polls.Add(1)%2 == 1 {
			return nil
		}

		return []string{"billet-a"}
	}}

	for range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)

		n, err := p.NextInterruption(ctx)

		cancel()

		if err != nil || n == nil {
			t.Fatalf("answered %+v, %v", n, err)
		}

		p.poolStops = poolStops{}
	}

	close(release)

	if got := reads.Load(); got != 1 {
		t.Fatalf("the pool was read %d times while one read was in flight", got)
	}
}

// countingDisk is a root disk whose pool's reads are counted and wait until released.
type countingDisk struct {
	RootDisk
	reads   *atomic.Int32
	release chan struct{}
}

func (d countingDisk) LostWrites(context.Context) ([]string, error) {
	d.reads.Add(1)
	<-d.release

	return nil, nil
}

// noWatcherDisk is a root disk without a pool.
type noWatcherDisk struct{ RootDisk }

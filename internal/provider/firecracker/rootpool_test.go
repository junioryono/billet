package firecracker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/lease"
)

// A FULL POOL NAMES EVERY GUEST ONCE, WITH THE ROOT-POOL-FULL REASON, AND FORGETS A
// GUEST NO LONGER LISTED, so a guest that comes back under the same name is named
// again.
func TestAFullPoolNamesEachGuestOnce(t *testing.T) {
	t.Parallel()

	var s poolStops
	a, b := &Instance{ID: "billet-a"}, &Instance{ID: "billet-b"}

	var named []string
	for range 3 {
		if n := s.next([]*Instance{a, b}); n != nil {
			if n.Reason != lease.RootPoolFullReason || n.Action != "root-pool-full" {
				t.Errorf("a notice for %s carried %+v", n.InstanceID, n)
			}

			named = append(named, n.InstanceID)
		}
	}

	if len(named) != 2 || named[0] != "billet-a" || named[1] != "billet-b" {
		t.Fatalf("a full pool named %v, want each guest once", named)
	}

	if n := s.next([]*Instance{b}); n != nil {
		t.Errorf("a guest already named was named again: %+v", n)
	}

	if n := s.next([]*Instance{a, b}); n == nil || n.InstanceID != "billet-a" {
		t.Errorf("a guest listed again after it went was not named: %+v", n)
	}
}

// fullDisk is a root disk whose pool is or is not full.
type fullDisk struct {
	RootDisk
	full bool
	err  error
	asks int
}

func (d *fullDisk) RootPoolFull(context.Context) (bool, error) {
	d.asks++

	return d.full, d.err
}

// A DISK WITH NO POOL NEVER ANSWERS, AND A POOL WITH ROOM IS ASKED AGAIN UNTIL THE
// CALLER GIVES UP; A POOL WHOSE STATE CANNOT BE READ IS AN ERROR, NEVER A FULL ONE.
func TestNextInterruptionWaitsUntilThePoolIsFull(t *testing.T) {
	poll := poolFullPoll
	poolFullPoll = 10 * time.Millisecond
	t.Cleanup(func() { poolFullPoll = poll })

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()

	if n, err := (&Provider{disk: noWatcherDisk{}}).NextInterruption(ctx); n != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a disk with no pool answered %+v, %v", n, err)
	}

	roomy := &fullDisk{}
	ctx, cancel = context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancel()

	if n, err := (&Provider{disk: roomy}).NextInterruption(ctx); n != nil || !errors.Is(err, context.DeadlineExceeded) ||
		roomy.asks < 2 {
		t.Errorf("a pool with room answered %+v, %v after %d asks", n, err, roomy.asks)
	}

	broken := &fullDisk{err: errors.New("dmsetup: timed out")}
	if n, err := (&Provider{disk: broken}).NextInterruption(t.Context()); n != nil || err == nil {
		t.Errorf("a pool that cannot be read answered %+v, %v", n, err)
	}
}

// noWatcherDisk is a root disk without a pool.
type noWatcherDisk struct{ RootDisk }

package firecracker

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/lease"
	"github.com/junioryono/billet/internal/provider"
)

// spaceWatcher is a root disk whose guests share a pool that can run out of space
// (internal/thinroot's, ADR-033). A disk without one has nothing to watch.
type spaceWatcher interface {
	// LostWrites answers the root disks whose guests may have lost writes to a full
	// pool, by name: a durable obligation, kept until each disk is discarded.
	LostWrites(ctx context.Context) ([]string, error)
}

// poolFullPoll is how often a provider whose root disks share a pool asks which
// guests must stop, and poolStopRepeat how long it waits before naming a guest again
// that is still running: a notice the node could not act on (a guest still being
// launched, a failure it could not record) is named again rather than lost.
var (
	poolFullPoll   = 5 * time.Second
	poolStopRepeat = 30 * time.Second
)

// poolStops is when each guest was last named for a stop: a full pool's, or rules that could
// not be put back.
type poolStops struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// NextInterruption names each guest the node must stop for a cause of this host's: one whose
// root disk the disk marks as having lost writes to a full pool, with lease.RootPoolFullReason
// (ADR-033), and one whose network allowlist's rules had gone and could not be put back, with
// lease.EgressUnrestoredReason (#1450). The node stops it and records the job disrupted; one
// still running poolStopRepeat after it was named is named again, until it is gone.
//
// A GUEST WHOSE WRITES FAIL MAY STILL REPORT SUCCESS: a guest's writes land in the
// host's page cache first and the failure surfaces in the host's writeback, where
// the guest never sees it, so billet ends every guest that was on the pool rather
// than let a job pass on lost writes. SO MAY A JOB WHOSE LIST WAS NOT IN FORCE, which
// may have reached anything meanwhile. A provider with neither a pool nor an egress
// host never answers: the call waits for ctx.
func (p *Provider) NextInterruption(ctx context.Context) (*provider.InterruptionNotice, error) {
	watcher, watches := p.disk.(spaceWatcher)

	endings := p.endingForStops
	if endings == nil && p.egress != nil {
		endings = p.egress.Ending
	}

	if !watches && endings == nil {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	list := p.listForStops
	if list == nil {
		list = p.List
	}

	// A POOL'S READ RUNS BESIDE THE POLL, one at a time: it can wait minutes on its lock, and an end
	// owed meanwhile is named at the next poll, never after it. Its channel holds its one answer, so a
	// read still going when this returns leaves nothing behind it.
	type poolRead struct {
		lost []string
		err  error
	}

	var reading chan poolRead

	for {
		var (
			lost, ending []string
			poolErr      error
		)

		if endings != nil {
			ending = endings()
		}

		if len(ending) > 0 {
			instances, err := list(ctx)
			if err != nil {
				return nil, err
			}

			if notice := p.poolStops.next(instances, nil, ending, time.Now()); notice != nil {
				return notice, nil
			}
		}

		if watches && reading == nil {
			reading = make(chan poolRead, 1)

			go func(answer chan<- poolRead) {
				l, err := watcher.LostWrites(ctx)
				answer <- poolRead{l, err}
			}(reading)
		}

		timer := time.NewTimer(poolFullPoll)

		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, ctx.Err()
		case r := <-reading:
			timer.Stop()

			reading, lost, poolErr = nil, r.lost, r.err
		case <-timer.C:
			continue
		}

		if len(lost) > 0 {
			instances, err := list(ctx)
			if err != nil {
				return nil, err
			}

			if notice := p.poolStops.next(instances, lost, ending, time.Now()); notice != nil {
				return notice, nil
			}
		}

		if poolErr != nil {
			return nil, poolErr
		}

		// A POOL READ WITH NOTHING OWED WAITS ITS POLL before the next, as it always has.
		wait := time.NewTimer(poolFullPoll)
		select {
		case <-ctx.Done():
			wait.Stop()

			return nil, ctx.Err()
		case <-wait.C:
		}
	}
}

// next is a notice for the first listed guest owed a stop, by its root disk's name (lost) or
// its egress key (ending), that was not named within poolStopRepeat, forgetting the guests no
// longer listed, or nil. A full pool is named first.
func (s *poolStops) next(instances []*Instance, lost, ending []string, now time.Time) *provider.InterruptionNotice {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.last == nil {
		s.last = map[string]time.Time{}
	}

	listed := map[string]bool{}
	for _, inst := range instances {
		listed[inst.ID] = true
	}

	for id := range s.last {
		if !listed[id] {
			delete(s.last, id)
		}
	}

	for _, cause := range []struct {
		names          []string
		action, reason string
	}{
		{lost, "root-pool-full", lease.RootPoolFullReason},
		{ending, "egress-unrestored", lease.EgressUnrestoredReason},
	} {
		for _, inst := range instances {
			if !slices.Contains(cause.names, inst.Name) {
				continue
			}

			if at, ok := s.last[inst.ID]; ok && now.Sub(at) < poolStopRepeat {
				continue
			}

			s.last[inst.ID] = now

			return &provider.InterruptionNotice{InstanceID: inst.ID, Action: cause.action, Reason: cause.reason}
		}
	}

	return nil
}

// AcknowledgeInterruption has nothing to acknowledge: the disk's marks are the record.
func (*Provider) AcknowledgeInterruption(context.Context, *provider.InterruptionNotice) error {
	return nil
}

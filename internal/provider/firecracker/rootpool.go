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

	for {
		var (
			lost    []string
			poolErr error
		)

		if notice := p.owedEnd(ctx, endings); notice != nil {
			return notice, nil
		}

		// A POOL'S READ RUNS BESIDE THE POLL, ONE AT A TIME, THE PROVIDER'S: it can wait minutes on
		// its lock, and an end owed meanwhile is named at the next poll, never after it; a read still
		// going when this returns is taken up by the next call, never begun again beside it.
		reading := p.poolRead(ctx, watcher, watches)

		timer := time.NewTimer(poolFullPoll)

		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, ctx.Err()
		case r := <-reading:
			timer.Stop()
			p.poolReadDone()

			lost, poolErr = r.lost, r.err
		case <-timer.C:
			continue
		}

		// AN END OWED WHILE IT WAS READ IS NAMED BEFORE ANYTHING IT SAYS.
		if notice := p.owedEnd(ctx, endings); notice != nil {
			return notice, nil
		}

		if len(lost) > 0 {
			instances, err := list(ctx)
			if err != nil {
				return nil, err
			}

			if notice := p.poolStops.next(instances, lost, nil, time.Now()); notice != nil {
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

// poolAnswer is one read of a pool: what it says lost writes, or why it could not be read.
type poolAnswer struct {
	lost []string
	err  error
}

// poolRead is the channel the pool's one read in flight answers on, begun when none is: a read a
// call left going is the next call's to take up.
func (p *Provider) poolRead(ctx context.Context, watcher spaceWatcher, watches bool) <-chan poolAnswer {
	if !watches {
		return nil
	}

	p.poolMu.Lock()
	defer p.poolMu.Unlock()

	if p.poolReading == nil {
		answer := make(chan poolAnswer, 1)
		p.poolReading = answer

		go func() {
			l, err := watcher.LostWrites(ctx)
			answer <- poolAnswer{l, err}
		}()
	}

	return p.poolReading
}

// poolReadDone says the read in flight has been taken up.
func (p *Provider) poolReadDone() {
	p.poolMu.Lock()
	defer p.poolMu.Unlock()

	p.poolReading = nil
}

// owedEnd is a notice for the first guest egress owes an end that this provider finds, by its own
// Find, never the whole List: one jail that cannot be read keeps no other's stop back.
func (p *Provider) owedEnd(ctx context.Context, endings func() []string) *provider.InterruptionNotice {
	if endings == nil {
		return nil
	}

	find := p.findForStops
	if find == nil {
		find = p.Find
	}

	// READ ONCE: what is owed is one answer, the one its instances were found for.
	owed := endings()

	var instances []*Instance

	for _, key := range owed {
		inst, ok, err := find(ctx, key)
		if err != nil || !ok {
			continue
		}

		instances = append(instances, inst)
	}

	if len(instances) == 0 {
		return nil
	}

	// ITS OWN REPEATS: these instances are not the whole inventory a full pool's are pruned by.
	return p.egressStops.next(instances, nil, owed, time.Now())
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

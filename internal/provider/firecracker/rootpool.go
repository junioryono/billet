package firecracker

import (
	"context"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/lease"
	"github.com/junioryono/billet/internal/provider"
)

// spaceWatcher is a root disk whose guests share a pool that can run out of space
// (internal/thinroot's, ADR-033). A disk without one has nothing to watch.
type spaceWatcher interface {
	// RootPoolFull reports whether the pool has run out of space, or failed, so its
	// guests' writes fail.
	RootPoolFull(ctx context.Context) (bool, error)
}

// poolFullPoll is how often a provider whose root disks share a pool asks whether it
// ran out. Each ask reads the pool's status without committing it.
var poolFullPoll = 5 * time.Second

// poolStops is the guests a full pool has been answered for, so each is named once.
type poolStops struct {
	mu   sync.Mutex
	sent map[string]bool
}

// NextInterruption names, one at a time, every guest on this node once its root
// disks' pool has run out of space or failed, with alloc's root-pool-full reason, so
// the node stops it and records the job disrupted (ADR-033).
//
// A GUEST WHOSE WRITES FAIL MAY STILL REPORT SUCCESS: a guest's writes land in the
// host's page cache first and the failure surfaces in the host's writeback, where
// the guest never sees it, so billet ends every guest on the pool rather than let a
// job pass on lost writes. A disk with no pool never answers: the call waits for ctx.
func (p *Provider) NextInterruption(ctx context.Context) (*provider.InterruptionNotice, error) {
	watcher, ok := p.disk.(spaceWatcher)
	if !ok {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	for {
		full, err := watcher.RootPoolFull(ctx)
		if err != nil {
			return nil, err
		}

		if full {
			instances, err := p.List(ctx)
			if err != nil {
				return nil, err
			}

			if notice := p.poolStops.next(instances); notice != nil {
				return notice, nil
			}
		}

		timer := time.NewTimer(poolFullPoll)
		select {
		case <-ctx.Done():
			timer.Stop()

			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// next is a notice for the first listed guest not yet named, forgetting the guests
// no longer listed, or nil when every one has been.
func (s *poolStops) next(instances []*Instance) *provider.InterruptionNotice {
	s.mu.Lock()
	defer s.mu.Unlock()

	listed := map[string]bool{}
	for _, inst := range instances {
		listed[inst.ID] = true
	}

	for id := range s.sent {
		if !listed[id] {
			delete(s.sent, id)
		}
	}

	if s.sent == nil {
		s.sent = map[string]bool{}
	}

	for _, inst := range instances {
		if !s.sent[inst.ID] {
			s.sent[inst.ID] = true

			return &provider.InterruptionNotice{InstanceID: inst.ID, Action: "root-pool-full",
				Reason: lease.RootPoolFullReason}
		}
	}

	return nil
}

// AcknowledgeInterruption has nothing to acknowledge: the pool is asked again.
func (*Provider) AcknowledgeInterruption(context.Context, *provider.InterruptionNotice) error {
	return nil
}

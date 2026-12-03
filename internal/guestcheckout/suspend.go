package guestcheckout

import (
	"context"
	"errors"
	"time"
)

// A workspace's suspension, as its guest prepares for it and is released from it (#514,
// ADR-017): before the node pauses the VM, the coding agent ends, every application is
// frozen behind the barrier, the home and the checkout are synced and the home is
// unmounted, so a restore never continues on a mounted client of the home; once the node
// has loaded the suspension and pushed the home back, the clock is set, the agent starts
// on its conversation and the applications are thawed last. What the guest says decides
// nothing for the node but whether it pauses and whether it releases.

// Workloads is what a suspend and a wake act on besides the agent.
type Workloads interface {
	// Freeze freezes every application, within ctx, and answers only once each is
	// proved frozen: an error leaves some of them frozen, which Thaw undoes.
	Freeze(ctx context.Context) error
	// Thaw thaws every application Freeze may have frozen, within ctx.
	Thaw(ctx context.Context) error
	// UnmountHome unmounts the owner's home, within ctx: an error is a home still mounted.
	// One that was not mounted is nothing to do.
	UnmountHome(ctx context.Context) error
	// RemountHome mounts the owner's home again, within ctx, from the document the guest's
	// receiver last mounted it from: one the guest was never handed is nothing to do, and
	// one already mounted is left as it is.
	RemountHome(ctx context.Context) error
	// SetClock sets the guest's clock to t.
	SetClock(t time.Time) error
}

// The bounds of a suspend and a wake, from the request's reading to the answer.
const (
	// FreezeAppsBound is how long the applications are given to be proved frozen, or
	// thawed.
	FreezeAppsBound = 10 * time.Second
	// UnmountBound is how long the home's unmount may take.
	UnmountBound = 5 * time.Second
	// SuspendBound is the most a suspend takes: its agent's end, the freeze, the sync, the
	// unmount, and a refusal's thaw.
	SuspendBound = AgentEndBound + FreezeAppsBound + SyncBound + UnmountBound + FreezeAppsBound
	// WakeBound is the most a wake takes: an unsuspend's remount, its agent's start and the
	// thaw.
	WakeBound = UnmountBound + AgentStartBound + FreezeAppsBound
	// WakeClockTolerance is how far the guest's clock may be from the node's time a wake
	// carries before it is set to it: the line's passage, microseconds over vsock.
	WakeClockTolerance = time.Second
)

// suspend prepares the guest for its capture. A refusal thaws what it froze; the agent's
// end and the home's unmount are the node's wake to put back, once it has pushed the home.
func (s *Server) suspend(ctx context.Context) Report {
	if s.Agent == nil || s.Workloads == nil {
		return unsettled(WhyNoAgent)
	}

	s.barrier.Lock()
	defer s.barrier.Unlock()

	endCtx, cancel := context.WithTimeout(ctx, AgentEndBound)
	ended := s.Agent.End(endCtx)

	cancel()

	if ended != nil {
		s.logf("the coding agent did not end within its bound before a suspend", ended)

		return unsettled(WhyAgent)
	}

	freezeCtx, cancel := context.WithTimeout(ctx, FreezeAppsBound)
	frozen := s.Workloads.Freeze(freezeCtx)

	cancel()

	if frozen != nil {
		s.logf("the applications could not all be proved frozen before a suspend", frozen)

		return s.thawRefusing(ctx, WhyApps)
	}

	if synced := s.sync(ctx); synced.State != Synced {
		return s.thawRefusing(ctx, synced.Why)
	}

	unmountCtx, cancel := context.WithTimeout(ctx, UnmountBound)
	unmounted := s.Workloads.UnmountHome(unmountCtx)

	cancel()

	// AN UNMOUNT THAT FAILED MAY HAVE DETACHED THE HOME FIRST, so the applications stay held:
	// thawed, they would run on the bare directory beneath it. The node's unsuspend mounts it
	// again and only then thaws them.
	if unmounted != nil {
		s.logf("the owner's home could not be unmounted before a suspend; the applications are held until an "+
			"unsuspend", unmounted)

		return unsettled(WhyHome)
	}

	return Report{State: Suspended}
}

// thawRefusing thaws the applications and answers why the suspend was refused: a thaw
// that fails says so instead, the applications still held being what the node must know.
func (s *Server) thawRefusing(ctx context.Context, why string) Report {
	thawCtx, cancel := context.WithTimeout(ctx, FreezeAppsBound)
	defer cancel()

	if err := s.Workloads.Thaw(thawCtx); err != nil {
		s.logf("the applications a refused suspend froze could not be thawed", err)

		return unsettled(WhyApps)
	}

	return unsettled(why)
}

// wake releases a restored suspension, or with remount an aborted one, at the node's time
// at: the clock first, then an aborted one's home, then the agent, then the applications,
// each only once the one before is proved. A refusal leaves the applications held, since a
// barrier released on an unknown step would run them on a wrong clock, without their
// home, or before their agent.
func (s *Server) wake(ctx context.Context, at time.Time, remount bool) Report {
	if s.Agent == nil || s.Workloads == nil {
		return unsettled(WhyNoAgent)
	}

	s.barrier.Lock()
	defer s.barrier.Unlock()

	if off := s.now().Sub(at); off > WakeClockTolerance || off < -WakeClockTolerance {
		if err := s.Workloads.SetClock(at); err != nil {
			s.logf("the clock could not be set to the node's before a wake", err)

			return unsettled(WhyClock)
		}
	}

	if remount {
		remountCtx, cancel := context.WithTimeout(ctx, UnmountBound)
		mounted := s.Workloads.RemountHome(remountCtx)

		cancel()

		if mounted != nil {
			s.logf("the owner's home could not be mounted again after an aborted suspend", mounted)

			return unsettled(WhyHome)
		}
	}

	startCtx, cancel := context.WithTimeout(ctx, AgentStartBound)
	started := s.Agent.Start(startCtx)

	cancel()

	// NOTHING ENDED, NOTHING STARTED: a guest whose suspend found no agent runs none.
	if started != nil && !errors.Is(started, ErrNotEnded) {
		s.logf("the coding agent could not be started before a wake released the applications", started)

		return unsettled(WhyAgent)
	}

	thawCtx, cancel := context.WithTimeout(ctx, FreezeAppsBound)
	defer cancel()

	if err := s.Workloads.Thaw(thawCtx); err != nil {
		s.logf("the applications could not be thawed on a wake", err)

		return unsettled(WhyApps)
	}

	return Report{State: Woken}
}

// now is the guest's clock.
func (s *Server) now() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}

	return time.Now()
}

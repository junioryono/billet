package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// What a workspace's checkout holds (#1039): the report a relay stream reads for the
// API, and the removal its owner asked without discard, carried out only on the guest's
// word, with every write to its checkout held, that the checkout is saved.

// savedStops are the computes whose VMM this process stopped on a saved checkout, so a
// removal asked again after its answer was lost, which finds no VMM, is answered by what
// it did rather than read as a checkout nobody can ask. Kept in memory only: a node
// process that never stopped one answers its absence as unread, which refuses the
// removal and loses nothing.
type savedStops struct {
	mu  sync.Mutex
	ids map[string]struct{}
	// removing holds one removal of each compute at a time, from its look for the
	// instance to what it remembers: two asks of one removal would otherwise each find the
	// instance, and the later, finding no jail under the provider's lock, answer unread for
	// a VMM the earlier stopped.
	removing map[string]chan struct{}
	// waiting counts the asks waiting for a removal under way.
	waiting int
	// order is the computes in the order they were added, the oldest first.
	order []string
}

// maxSavedStops bounds the computes remembered, the oldest forgotten first: forgetting one
// costs a refused removal.
const maxSavedStops = 1024

func (s *savedStops) add(compute string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.ids == nil {
		s.ids = map[string]struct{}{}
	}

	if _, ok := s.ids[compute]; ok {
		return
	}

	if len(s.order) >= maxSavedStops {
		delete(s.ids, s.order[0])
		s.order = s.order[1:]
	}

	s.ids[compute] = struct{}{}
	s.order = append(s.order, compute)
}

// hold takes compute's removal, waiting for one under way within ctx, and answers what
// lets it go.
func (s *savedStops) hold(ctx context.Context, compute string) (func(), error) {
	for {
		s.mu.Lock()

		held, busy := s.removing[compute]
		if !busy {
			if s.removing == nil {
				s.removing = map[string]chan struct{}{}
			}

			done := make(chan struct{})
			s.removing[compute] = done
			s.mu.Unlock()

			return func() {
				s.mu.Lock()
				delete(s.removing, compute)
				s.mu.Unlock()
				close(done)
			}, nil
		}

		s.waiting++
		s.mu.Unlock()

		select {
		case <-held:
			s.mu.Lock()
			s.waiting--
			s.mu.Unlock()
		case <-ctx.Done():
			s.mu.Lock()
			s.waiting--
			s.mu.Unlock()

			return nil, fmt.Errorf("wait for %s's removal under way: %w", compute, ctx.Err())
		}
	}
}

func (s *savedStops) has(compute string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, ok := s.ids[compute]

	return ok
}

// agentMayHaveEnded says whether the settle out answers may have ended the guest's coding
// agent: one settled, or unsettled where its agent was asked to end (its end, its sync, or
// a guest that did not answer); never one too old to be asked, or with no agent.
func agentMayHaveEnded(out *nodeapi.WorkspaceResult) bool {
	switch {
	case out.HomeSettled:
		return true
	case out.HomeUnsettled == provider.UnsettledAgent, out.HomeUnsettled == provider.UnsettledSync,
		out.HomeUnsettled == provider.UnsettledUnanswered:
		return true
	default:
		return false
	}
}

// resumeAgent starts again the coding agent a settle ended, once the removal it was ended
// for is refused, and says so in out when it could not: the workspace runs on without it.
func (r *Runner) resumeAgent(ctx context.Context, cmd nodeapi.WorkspaceCommand, instance string,
	out *nodeapi.WorkspaceResult,
) {
	ended := agentMayHaveEnded(out)

	// THE REFUSED REMOVAL STOPPED NOTHING: what the settle said is not a stop's.
	out.HomeSettled, out.HomeUnsettled = false, ""

	if !ended {
		return
	}

	settler, ok := r.provider.(provider.HomeSettler)
	if !ok {
		out.AgentNotRestarted = true

		return
	}

	// NOT CANCELLED WITH THE COMMAND: a node stopping mid-removal must not leave the agent the
	// settle ended stopped. Its own bound is the guest's.
	err := settler.ResumeAgent(context.WithoutCancel(ctx), instance)

	// NOTHING THE SETTLE ENDED (its guest says so, or is too old to have ended anything):
	// nothing was started, nor left stopped.
	if why := provider.UnsettledWhy(err); why == provider.UnsettledNoAgent || why == provider.UnsettledTooOld {
		return
	}

	if err != nil {
		r.log.Warn("a refused removal's workspace runs without its coding agent: it could not be started again",
			"compute", cmd.Compute, "workspace", cmd.Workspace, "error", err)

		out.AgentNotRestarted = true

		return
	}

	out.AgentRestarted = true
}

// workspaceDestroySaved stops a running workspace's VMM only once its guest, every write
// to its checkout held, reports the checkout saved. A checkout that holds work, or cannot
// be read that way, is answered so and its VMM left running, untouched; anything else
// this node cannot tell is an error, and the plane asks again.
func (r *Runner) workspaceDestroySaved(ctx context.Context, cmd nodeapi.WorkspaceCommand,
	out *nodeapi.WorkspaceResult,
) error {
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	keeper, ok := r.provider.(provider.CheckoutKeeper)
	if !ok {
		// NO BACKEND THAT READS A CHECKOUT, NO REMOVAL ON ITS WORD: the removal is refused,
		// and discard is the way past it.
		out.CheckoutUnread = true

		return nil
	}

	release, err := r.savedStops.hold(ctx, cmd.Compute)
	if err != nil {
		return err
	}
	defer release()

	// A VMM THIS PROCESS STOPPED ON A SAVED CHECKOUT is that stop, asked again, once what
	// its teardown left (a failure after the stop) is finished, by a teardown that never
	// stops a VMM it finds executing.
	if r.savedStops.has(cmd.Compute) {
		if err := keeper.FinishSaved(ctx, name); err != nil {
			return fmt.Errorf("finish the teardown of %s, stopped on its saved checkout: %w", name, err)
		}

		out.Stopped = true

		return r.releaseStoppedHome(ctx, cmd, out)
	}

	_, found, err := r.provider.Find(ctx, name)
	if err != nil {
		return fmt.Errorf("find %s: %w", name, err)
	}

	if !found {
		// ANY OTHER ABSENCE is a checkout nobody can ask now, never one that is saved. It is
		// still the provider's proof its VMM is gone, so the compute's home is let go of
		// before the answer, as a destroy would: a process that stopped it and failed its
		// revoke may not be this one.
		if err := r.releaseHome(ctx, cmd.Compute, homeHint(cmd)); err != nil {
			return err
		}

		out.CheckoutUnread = true

		return nil
	}

	// ITS OWNER'S HOME SETTLED BEFORE THE FREEZE (#1316), which must reach the kill within
	// its bound: the agent ended, the home written back. A removal then refused starts the
	// agent again.
	asked := r.settleHome(ctx, cmd, name, false, out)

	teardown, err := keeper.DestroySaved(ctx, name)
	if teardown == provider.TeardownStopped {
		r.settleOutlived(asked, out)
	}

	// A VMM NOT PROVED STOPPED BY AN ERROR runs on: the agent the settle may have ended is
	// started again, whatever refused or failed the removal.
	if err != nil && teardown != provider.TeardownStopped {
		r.resumeAgent(ctx, cmd, name, out)
	}

	// A STOP IS REMEMBERED THOUGH WHAT FOLLOWED IT FAILED: the removal is asked again, and
	// may find no instance left to ask.
	if teardown == provider.TeardownStopped {
		r.savedStops.add(cmd.Compute)
	}

	switch {
	case errors.Is(err, provider.ErrCheckoutUnsaved):
		r.log.Info("a removal was refused: its guest reported its checkout holds work that is nowhere else",
			"compute", cmd.Compute, "workspace", cmd.Workspace)

		out.CheckoutUnsaved = true

		return nil
	case errors.Is(err, provider.ErrCheckoutUnread):
		r.log.Info("a removal was refused: what its checkout holds could not be read with its writes held",
			"compute", cmd.Compute, "workspace", cmd.Workspace, "error", err)

		out.CheckoutUnread = true

		return nil
	case err != nil:
		return fmt.Errorf("stop %s on its saved checkout: %w", name, err)
	}

	out.Stopped = teardown == provider.TeardownStopped

	if out.Stopped {
		return r.releaseStoppedHome(ctx, cmd, out)
	}

	return nil
}

// releaseStoppedHome lets go of what a compute stopped on its saved checkout was given to
// its owner's home, as a destroy does, by its record or, with none, the home the removal
// names: NOT STOPPED UNTIL IT IS, since the plane releases the compute on that answer and
// sends nothing after it. The stop stays remembered, so the removal asked again finishes it
// and asks the home again.
func (r *Runner) releaseStoppedHome(ctx context.Context, cmd nodeapi.WorkspaceCommand,
	out *nodeapi.WorkspaceResult,
) error {
	if err := r.releaseHome(ctx, cmd.Compute, homeHint(cmd)); err != nil {
		out.Stopped = false

		return err
	}

	return nil
}

// openWorkspaceAgentStart asks a workspace's guest for its owner's start of its coding agent
// (#1462), a restart for StreamWorkspaceAgentRestart, only for a compute the ledger charges to
// this node as a workspace: the provider writes the one request the kind names, once, and the
// plane only reads the guest's answer, which this process never reads. A refusal is billet's
// own words, as every stream's is.
func (r *Runner) openWorkspaceAgentStart(ctx context.Context, open nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	instance, err := instanceOf(open.Compute)
	if err != nil {
		return nil, refuse(nodeapi.StreamNotFound, "the open names no compute")
	}

	computes, err := r.workspaceComputesOrUnknown(ctx)
	if err != nil {
		r.log.Warn("could not tell whether a relay stream names a workspace here", "compute", open.Compute,
			"error", err)

		return nil, refuse(nodeapi.StreamUnavailable, "this node could not tell which workspaces it runs")
	}

	if computes[open.Compute] != workspace.KindWorkspace {
		return nil, refuse(nodeapi.StreamNotFound, "this node runs no such workspace")
	}

	starter, ok := r.provider.(provider.AgentStarter)
	if !ok {
		return nil, refuse(nodeapi.StreamUnavailable, "this node's backend cannot start a workspace's agent")
	}

	stream, err := starter.OpenAgentStart(ctx, instance, open.Kind == nodeapi.StreamWorkspaceAgentRestart)
	if err == nil {
		// THE PLANE ONLY READS: the guest's one request is this node's.
		return readOnlyStream{stream}, nil
	}

	r.log.Info("could not ask a workspace's guest its owner's start of its agent", "compute", open.Compute,
		"error", err)

	switch {
	case errors.Is(err, provider.ErrNoGuestListener):
		return nil, refuse(nodeapi.StreamNoListener, "nothing in the workspace is serving its agent's start")
	case errors.Is(err, provider.ErrWorkspaceNotRunning):
		return nil, refuse(nodeapi.StreamNotRunning, "the workspace could not be proved running yet")
	case errors.Is(err, provider.ErrNotWorkspace):
		return nil, refuse(nodeapi.StreamNotFound, "this node runs no such workspace")
	default:
		return nil, refuse(nodeapi.StreamUnavailable, "this node could not reach the workspace")
	}
}

// openWorkspaceCheckout asks a workspace's guest what its checkout holds, only for a
// compute the ledger charges to this node as a workspace, and answers the stream the
// guest's answer comes on, which this process never reads.
func (r *Runner) openWorkspaceCheckout(ctx context.Context, open nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	instance, err := instanceOf(open.Compute)
	if err != nil {
		return nil, refuse(nodeapi.StreamNotFound, "the open names no compute")
	}

	computes, err := r.workspaceComputesOrUnknown(ctx)
	if err != nil {
		r.log.Warn("could not tell whether a relay stream names a workspace here", "compute", open.Compute,
			"error", err)

		return nil, refuse(nodeapi.StreamUnavailable, "this node could not tell which workspaces it runs")
	}

	if computes[open.Compute] != workspace.KindWorkspace {
		return nil, refuse(nodeapi.StreamNotFound, "this node runs no such workspace")
	}

	keeper, ok := r.provider.(provider.CheckoutKeeper)
	if !ok {
		return nil, refuse(nodeapi.StreamUnavailable, "this node's backend cannot read a workspace's checkout")
	}

	stream, err := keeper.OpenCheckoutReport(ctx, instance)
	if err == nil {
		return stream, nil
	}

	r.log.Info("could not ask a workspace's guest what its checkout holds", "compute", open.Compute, "error", err)

	switch {
	case errors.Is(err, provider.ErrNoGuestListener):
		return nil, refuse(nodeapi.StreamNoListener, "nothing in the workspace is serving its checkout")
	case errors.Is(err, provider.ErrWorkspaceNotRunning):
		return nil, refuse(nodeapi.StreamNotRunning, "the workspace could not be proved running yet")
	case errors.Is(err, provider.ErrNotWorkspace):
		return nil, refuse(nodeapi.StreamNotFound, "this node runs no such workspace")
	default:
		return nil, refuse(nodeapi.StreamUnavailable, "this node could not reach the workspace")
	}
}

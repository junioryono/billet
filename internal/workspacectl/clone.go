package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

// A NEW WORKSPACE'S CHECKOUT IS A CLONE OF ITS REPOSITORY (#1150). Its first VMM's
// launch asks the guest for it, the guest clones before anything of the owner's runs,
// and each pass asks a running workspace whose clone is pending what became of it, until
// the guest says. What the guest says is its own word: it is recorded, shown to the
// owner, and decides nothing.

// cloneBudget bounds the wall-clock time one pass spends asking what became of clones,
// so hosts slow to answer never hold up the pass's other steps; the next pass begins
// where this one stopped (cloneNext).
const cloneBudget = 20 * time.Second

// cloneFor is what a create's start asks of its clone: the clone to send, or the reason
// none is (its host's process predates the clone, or the start carries no repository
// token, without which nothing proves the repository cloned is the one the workspace was
// created for). Neither for a fork, nor for a workspace whose clone is not pending.
func cloneFor(ws workspace.Workspace, target nodeplane.WorkspaceTarget, tokened bool) (
	*nodeapi.WorkspaceClone, workspace.CloneRefusal,
) {
	switch {
	case ws.ForkedFrom != "" || ws.Clone != workspace.ClonePending:
		return nil, ""
	case target.Wire < nodeapi.VersionWorkspaceClone:
		return nil, workspace.CloneHostPredates
	case !tokened:
		return nil, workspace.CloneNoToken
	}

	return &nodeapi.WorkspaceClone{Ref: ws.Ref}, ""
}

// startingWithoutClone records why a create's start asks no clone, before the start is
// sent, and only for a compute no host was ever asked to start: one asked before may have
// carried a clone its guest is running, and is left pending for its host to say. Recorded
// first, so no crash between the start and its record leaves the clone pending for good.
func (c *Controller) startingWithoutClone(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	why workspace.CloneRefusal,
) error {
	if why == "" || cmp.Phase != workspace.PhasePlaced {
		return nil
	}

	return c.alloc.SetWorkspaceClone(ctx, ws.ID, workspace.CloneRefused, why)
}

// clones asks the host of each running workspace whose clone is pending what became of
// it, at most once each findEvery per compute and for at most cloneBudget a pass, taking
// the workspaces in turn across passes, and records what the guest says once it has
// ended. An answer that cannot be read, or none, leaves the clone pending.
func (c *Controller) clones(ctx context.Context) error {
	open, err := c.alloc.OpenWorkspaces(ctx)
	if err != nil {
		return err
	}

	var pending []workspace.Workspace

	asked := map[string]bool{}

	for idx := range open {
		ws := &open[idx]
		if ws.Clone == workspace.ClonePending && ws.State == workspace.StateRunning && ws.CurrentCompute != "" {
			pending = append(pending, *ws)
			asked[ws.CurrentCompute] = true
		}
	}

	for id := range c.cloneAsked {
		if !asked[id] {
			delete(c.cloneAsked, id)
		}
	}

	if len(pending) == 0 {
		return nil
	}

	start := c.cloneNext % len(pending)
	began := time.Now()

	var errs []error

	for i := range pending {
		if time.Since(began) >= cloneBudget {
			c.cloneNext = start + i

			return errors.Join(errs...)
		}

		ws := pending[(start+i)%len(pending)]
		if err := c.clone(ctx, ws); err != nil {
			errs = append(errs, fmt.Errorf("workspace %s's clone: %w", ws.ID, err))
		}
	}

	c.cloneNext = start + len(pending)

	return errors.Join(errs...)
}

// clone asks one running workspace's host what became of its clone.
func (c *Controller) clone(ctx context.Context, ws workspace.Workspace) error {
	now := c.now()
	if last, ok := c.cloneAsked[ws.CurrentCompute]; ok && now.Sub(last) < c.findEvery {
		return nil
	}

	cmp, err := c.alloc.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		return err
	}

	if cmp.Phase != workspace.PhaseRunning {
		return nil
	}

	// A HOST BELOW THE CLONE'S WIRE IS ASKED NOTHING, and the clone waits for one that can
	// say: an earlier process of it may have asked the guest for the clone.
	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok || target.Wire < nodeapi.VersionWorkspaceClone {
		return nil
	}

	c.cloneAsked[ws.CurrentCompute] = now

	res, _, err := c.Ask(ctx, cmp.Node, nodeapi.CommandWorkspaceClone,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider, Workspace: ws.ID},
		nodeplane.WorkspaceDispatch{Provider: cmp.Provider})
	if err != nil {
		return err
	}

	// COULD-NOT-TELL IS A CLONE STILL PENDING, never a failed one: asked again later.
	if !res.OK || res.Workspace == nil || res.Workspace.Clone == nil {
		c.log.Debug("what became of a workspace's clone could not be told; it is asked again", "workspace", ws.ID,
			"compute", cmp.ID, "node", cmp.Node, "reason", res.Error)

		return nil
	}

	state, why, settled := cloneOutcome(*res.Workspace.Clone)
	if !settled {
		return nil
	}

	if state == workspace.CloneRefused {
		c.log.Warn("a workspace's repository was not cloned into its checkout; a reason the guest gave is its "+
			"own word", "workspace", ws.ID, "repository", ws.Repository, "ref", ws.Ref, "reason", string(why))
	}

	if err := c.alloc.SetWorkspaceClone(ctx, ws.ID, state, why); err != nil {
		return fmt.Errorf("record what became of the clone: %w", err)
	}

	return nil
}

// cloneOutcome reads a host's answer: the outcome to record, or false for one still
// pending, or one in no form a host of this billet's gives (a host's own answer beside
// the guest's, or both of the host's), which is could-not-tell.
func cloneOutcome(o nodeapi.CloneOutcome) (workspace.CloneState, workspace.CloneRefusal, bool) {
	guestSaid := o.State != "" || o.Reason != "" || o.Commit != ""

	switch {
	case o.GoldenPredates && !o.NotAsked && !guestSaid:
		return workspace.CloneRefused, workspace.CloneGoldenPredates, true
	case o.NotAsked && !o.GoldenPredates && !guestSaid:
		// A VMM ITS HOST NEVER ASKED TO CLONE: a launch whose checkout an earlier one had
		// already marked, from a process that asked none. Its guest never clones.
		return workspace.CloneRefused, workspace.CloneNotAsked, true
	case o.GoldenPredates || o.NotAsked:
		return "", "", false
	}

	outcome := guestclone.Outcome{State: guestclone.State(o.State), Reason: guestclone.Reason(o.Reason),
		Commit: o.Commit}
	if outcome.Check() != nil {
		return "", "", false
	}

	switch outcome.State {
	case guestclone.Cloned:
		return workspace.CloneCloned, "", true
	case guestclone.Refused:
		why := workspace.CloneRefusal(outcome.Reason)

		return workspace.CloneRefused, why, why.Valid()
	case guestclone.Pending:
	}

	return "", "", false
}

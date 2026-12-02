package workspacectl

import (
	"context"
	"errors"
	"fmt"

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

// cloneFor is the clone a create's start asks of target, and whether one is asked: only
// a workspace recorded with its clone pending, never a fork, and only of a process at
// the wire that carries one. A start on an older process goes ahead without, and its
// workspace says its host predates the clone once it has started.
func cloneFor(ws workspace.Workspace, target nodeplane.WorkspaceTarget) (*nodeapi.WorkspaceClone, bool) {
	if ws.ForkedFrom != "" || ws.Clone != workspace.ClonePending {
		return nil, false
	}

	if target.Wire < nodeapi.VersionWorkspaceClone {
		return nil, true
	}

	return &nodeapi.WorkspaceClone{Ref: ws.Ref}, true
}

// startedWithClone records, once a create's start has run, that its host predates the
// clone when it was started without one.
func (c *Controller) startedWithClone(ctx context.Context, ws workspace.Workspace, asked bool,
	clone *nodeapi.WorkspaceClone,
) {
	if !asked || clone != nil {
		return
	}

	c.recordClone(ctx, ws, workspace.CloneRefused, workspace.CloneHostPredates)
}

// clones asks the host of each running workspace whose clone is pending what became of
// it, at most once each findEvery per compute, and records what the guest says once it
// has ended. An answer that cannot be read, or none, leaves the clone pending.
func (c *Controller) clones(ctx context.Context) error {
	open, err := c.alloc.OpenWorkspaces(ctx)
	if err != nil {
		return err
	}

	asked := map[string]bool{}

	var errs []error

	for idx := range open {
		ws := &open[idx]
		if ws.Clone != workspace.ClonePending || ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
			continue
		}

		asked[ws.CurrentCompute] = true

		if err := c.clone(ctx, *ws); err != nil {
			errs = append(errs, fmt.Errorf("workspace %s's clone: %w", ws.ID, err))
		}
	}

	for id := range c.cloneAsked {
		if !asked[id] {
			delete(c.cloneAsked, id)
		}
	}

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
		c.log.Warn("a workspace's repository was not cloned into its checkout; the guest's reason is its own word",
			"workspace", ws.ID, "repository", ws.Repository, "ref", ws.Ref, "reason", string(why))
	}

	c.recordClone(ctx, ws, state, why)

	return nil
}

// cloneOutcome reads a host's answer: the outcome to record, or false for one still
// pending, never asked of this VMM, or not one the guest's words allow.
func cloneOutcome(o nodeapi.CloneOutcome) (workspace.CloneState, workspace.CloneRefusal, bool) {
	switch {
	case o.GoldenPredates:
		return workspace.CloneRefused, workspace.CloneGoldenPredates, true
	case o.NotAsked:
		// A VMM ITS HOST NEVER ASKED TO CLONE: a launch whose checkout an earlier one had
		// already marked, from a process that asked none. Its guest never clones, so its
		// host is said to predate the clone.
		return workspace.CloneRefused, workspace.CloneHostPredates, true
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

// recordClone records what became of ws's clone, logging a failure to record it: the
// next pass asks again.
func (c *Controller) recordClone(ctx context.Context, ws workspace.Workspace, state workspace.CloneState,
	why workspace.CloneRefusal,
) {
	if err := c.alloc.SetWorkspaceClone(ctx, ws.ID, state, why); err != nil {
		c.log.Warn("could not record what became of a workspace's clone; it is asked again", "workspace", ws.ID,
			"error", err)
	}
}

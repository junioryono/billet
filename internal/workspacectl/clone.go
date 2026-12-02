package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
// each ask held to what is left of it, so hosts slow to answer never hold up the pass's
// other steps; the next pass begins where this one stopped (cloneNext).
const cloneBudget = 20 * time.Second

// cloneBackoffMax bounds how far apart the asks of a host that does not answer grow: each
// unanswered ask doubles the interval from findEvery, so a guest that never answers costs
// its node's command loop less and less.
const cloneBackoffMax = 10 * time.Minute

// cloneAskBound bounds one ask within the step's budget, so a command waiting in the
// queue of a node busy with a golden build or a suspend, or of one that stopped polling,
// costs a pass this long and never the whole budget.
const cloneAskBound = 8 * time.Second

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

// clones asks the host of each running workspace whose clone is pending what became of
// it, at most once each findEvery per compute and for at most cloneBudget a pass, taking
// the workspaces in turn across passes, and records what the guest says once it has
// ended. An answer that cannot be read, or none, leaves the clone pending.
func (c *Controller) clones(ctx context.Context) error {
	// THE WHOLE STEP IS HELD TO ITS BUDGET, its read of the ledger included, and each ask
	// to its own bound within it (cloneAskBound).
	budget, cancel := context.WithTimeout(ctx, cloneBudget)
	defer cancel()

	open, err := c.alloc.OpenWorkspaces(budget)
	if err != nil {
		if ctx.Err() == nil && budget.Err() != nil {
			c.log.Warn("the ledger did not list the open workspaces within the clones' budget; their clones are "+
				"asked next pass", "budget", cloneBudget, "error", err)

			return nil
		}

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

	for id := range c.cloneUnanswered {
		if !asked[id] {
			delete(c.cloneUnanswered, id)
		}
	}

	if len(pending) == 0 {
		return nil
	}

	start := c.cloneNext % len(pending)

	// THE COMPUTE THE LAST PASS'S BUDGET CUT SHORT GOES FIRST, found by its id, since the
	// pending set may have changed around it; one cut short again while first is moved past,
	// so no host slow to answer holds every pass's remainder.
	retried := c.cloneFirst
	c.cloneFirst = ""

	if at := slices.IndexFunc(pending, func(ws workspace.Workspace) bool {
		return retried != "" && ws.CurrentCompute == retried
	}); at >= 0 {
		start = at
	}

	var errs []error

	for i := range pending {
		ws := pending[(start+i)%len(pending)]

		// NOT REACHED THIS PASS: the next begins here, its first ask not yet cut short.
		if budget.Err() != nil {
			c.cloneNext = start + i

			return errors.Join(errs...)
		}

		// AN ERROR THE BUDGET'S END CAUSED is the step's own lateness, never a failure.
		cut, err := c.clone(budget, ws)
		if err != nil && ctx.Err() == nil && budget.Err() == nil {
			errs = append(errs, fmt.Errorf("workspace %s's clone: %w", ws.ID, err))
		}

		switch {
		case cut && i == 0 && ws.CurrentCompute == retried:
			c.cloneNext = start + 1

			return errors.Join(errs...)
		case cut:
			c.cloneNext, c.cloneFirst = start+i, ws.CurrentCompute

			return errors.Join(errs...)
		case budget.Err() != nil:
			c.cloneNext = start + i + 1

			return errors.Join(errs...)
		}
	}

	c.cloneNext = start + len(pending)

	return errors.Join(errs...)
}

// cloneInterval is how long after its last ask a compute's host is asked again: findEvery,
// doubled for each ask in a row its guest left unanswered, at most cloneBackoffMax.
func (c *Controller) cloneInterval(compute string) time.Duration {
	interval := c.findEvery

	for range c.cloneUnanswered[compute] {
		if interval >= cloneBackoffMax/2 {
			return cloneBackoffMax
		}

		interval *= 2
	}

	return interval
}

// clone asks one running workspace's host what became of its clone, and reports whether
// the step's budget cut its ask short.
func (c *Controller) clone(ctx context.Context, ws workspace.Workspace) (bool, error) {
	now := c.now()
	if last, ok := c.cloneAsked[ws.CurrentCompute]; ok && now.Sub(last) < c.cloneInterval(ws.CurrentCompute) {
		return false, nil
	}

	cmp, err := c.alloc.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		// A READ THE STEP'S BUDGET CUT SHORT is the budget's, and its compute goes first next
		// pass.
		return ctx.Err() != nil, err
	}

	if cmp.Phase != workspace.PhaseRunning {
		return false, nil
	}

	// A HOST BELOW THE CLONE'S WIRE IS ASKED NOTHING, and the clone waits for one that can
	// say: an earlier process of it may have asked the guest for the clone.
	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok || target.Wire < nodeapi.VersionWorkspaceClone {
		return false, nil
	}

	c.cloneAsked[ws.CurrentCompute] = c.now()

	askCtx, cancel := context.WithTimeout(ctx, cloneAskBound)
	defer cancel()

	res, _, err := c.Ask(askCtx, cmp.Node, nodeapi.CommandWorkspaceClone,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider, Workspace: ws.ID},
		nodeplane.WorkspaceDispatch{Provider: cmp.Provider})
	// AN ASK THE STEP'S OWN BUDGET CUT SHORT is charged to nobody: asked again next pass.
	if cutShort(ctx, res, err) {
		delete(c.cloneAsked, ws.CurrentCompute)

		return true, nil
	}

	if err != nil {
		// AN ASK NO ANSWER ENDED IS AN UNANSWERED ONE, spaced out like a guest's silence,
		// and its own bound running out is no failure of the pass.
		c.cloneUnanswered[ws.CurrentCompute]++

		if askCtx.Err() != nil {
			c.log.Debug("a host did not answer what became of a workspace's clone in time; it is asked again",
				"workspace", ws.ID, "compute", cmp.ID, "node", cmp.Node)

			return false, nil
		}

		return false, err
	}

	// COULD-NOT-TELL IS A CLONE STILL PENDING, never a failed one: asked again later, and
	// less often each time in a row.
	if !res.OK || res.Workspace == nil || res.Workspace.Clone == nil {
		c.cloneUnanswered[ws.CurrentCompute]++

		c.log.Debug("what became of a workspace's clone could not be told; it is asked again", "workspace", ws.ID,
			"compute", cmp.ID, "node", cmp.Node, "reason", res.Error)

		return false, nil
	}

	// ONLY AN ANSWER IN A FORM A HOST GIVES puts the asks back at the find interval: one
	// in none is unanswered, as silence is.
	state, why, settled := cloneOutcome(*res.Workspace.Clone)
	if !settled && !clonePending(*res.Workspace.Clone) {
		c.cloneUnanswered[ws.CurrentCompute]++

		return false, nil
	}

	delete(c.cloneUnanswered, ws.CurrentCompute)

	if !settled {
		return false, nil
	}

	if state == workspace.CloneRefused {
		c.log.Warn("a workspace's repository was not cloned into its checkout; a reason the guest gave is its "+
			"own word", "workspace", ws.ID, "repository", ws.Repository, "ref", ws.Ref, "reason", string(why))
	}

	// RECORDED THOUGH THE STEP'S BUDGET ENDS: the answer is in hand, and a record lost to
	// the budget would wait a find interval for the next ask.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
	defer cancel()

	// A RECORD THAT FAILED IS SAID, whatever became of the budget, and asked again next pass.
	if err := c.alloc.SetWorkspaceClone(recordCtx, ws.ID, state, why); err != nil {
		delete(c.cloneAsked, ws.CurrentCompute)

		c.log.Warn("could not record what became of a workspace's clone; it is asked again", "workspace", ws.ID,
			"error", err)

		return false, fmt.Errorf("record what became of the clone: %w", err)
	}

	return false, nil
}

// cutShort reports whether an ask ended by the step's budget ending before any answer:
// one that failed, or one its node was never handed (NotAttempted, which a node never
// answers a workspace_clone with), once the budget has ended. A delivered answer, could-
// not-tell included, is an answer, whenever it came.
func cutShort(ctx context.Context, res nodeapi.CommandResult, err error) bool {
	if ctx.Err() == nil {
		return false
	}

	return err != nil || (!res.OK && res.Workspace != nil && res.Workspace.NotAttempted)
}

// clonePending reports whether a host's answer is the guest's well-formed word that its
// clone has not ended.
func clonePending(o nodeapi.CloneOutcome) bool {
	return !o.GoldenPredates && !o.NotAsked && guestclone.State(o.State) == guestclone.Pending &&
		(guestclone.Outcome{State: guestclone.Pending, Reason: guestclone.Reason(o.Reason), Commit: o.Commit}).Check() == nil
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

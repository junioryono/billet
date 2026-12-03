package workspacectl

import (
	"context"
	"fmt"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

// removeSaved carries out a workspace's guarded removal, its owner's without discard
// (#1039): its node stops the VMM only once its guest, every write to its checkout held,
// reports the checkout saved, and the destroy begins on that proof. A checkout that holds
// work, or cannot be read so, refuses the removal: the request is cleared, the workspace
// runs on untouched, and why is recorded for its owner. Anything the node did not answer is
// asked again on a later pass, with a fresh freeze.
//
// A GUARDED REMOVAL NEVER BECOMES A PLAIN DESTROY on a host that cannot read a checkout
// (wire below VersionWorkspaceCheckout, or a backend without the capability): that would
// be the very removal the owner did not ask for.
func (c *Controller) removeSaved(ctx context.Context, ws workspace.Workspace) error {
	// A REFUSAL IS RECORDED THOUGH THE PASS WAS CANCELLED: the node's answer is the
	// owner's to read, and a pass ended after it would otherwise lose it, the removal asked
	// again with the guest frozen again. The claim and the epoch fence it.
	//
	// AND WHAT ITS HOME HELD BEFORE IS WHAT IT HOLDS, nothing having stopped (#1316): never an
	// earlier ask's placeholder.
	refuse := func(why workspace.RemovalRefusal) error {
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
		defer cancel()

		c.keepHome(recordCtx, ws)

		return c.alloc.RefuseRemoval(recordCtx, ws.ID, ws.Epoch, why)
	}

	if ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		return refuse(workspace.RemovalNotRunning)
	}

	cmp, err := c.alloc.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		return err
	}

	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok {
		// NOT REGISTERED HERE NOW: nothing can be asked, and the request waits for the host,
		// whose absence its presence checks prove or not.
		return nil
	}

	if target.Wire < nodeapi.VersionWorkspaceCheckout {
		c.log.Warn("a removal was refused: its host's billet cannot read a workspace's checkout",
			"workspace", ws.ID, "node", cmp.Node, "wire", target.Wire)

		return refuse(workspace.RemovalUnread)
	}

	// THE HOME ITS NODE LETS GO OF, named as a destroy names it (#513): a removal answered
	// stopped releases the compute too, and a node whose record of it was lost lets go of
	// this. A hint, so a removal is never held for it: one that cannot be read goes without.
	home, err := c.namedHome(ctx, cmp, target.Wire)
	if err != nil {
		c.log.Warn("a removal goes without naming its home, which could not be read", "compute", cmp.ID,
			"error", err)

		home = nil

		// AND WHAT BECOMES OF IT IS COULD-NOT-TELL (#1316), as a destroy's is.
		c.setHome(ctx, ws.ID, cmp, nodeapi.HomeUnanswered)
	}

	// COULD-NOT-TELL UNTIL ITS NODE SAYS (#1316): an answer lost after the VMM stopped is asked
	// again and finds no VMM to settle, so the home is recorded unanswered first, and only
	// what the node answers changes it.
	c.homeUnanswered(ctx, ws.ID, cmp, home)

	res, _, err := c.Ask(ctx, cmp.Node, nodeapi.CommandWorkspaceDestroySaved,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider, Workspace: ws.ID, Home: home},
		nodeplane.WorkspaceDispatch{Provider: cmp.Provider, MinWire: nodeapi.VersionWorkspaceCheckout})
	if err != nil {
		return err
	}

	if !res.OK {
		// NOTHING ACTED ON IT, OR NOTHING ANSWERED: asked again, the guest's writes let go
		// whatever the node got to.
		return fmt.Errorf("remove workspace %s on %s: %s", ws.ID, cmp.Node, res.Error)
	}

	// A REFUSED REMOVAL WHOSE SETTLE MAY HAVE ENDED THE AGENT says whether its node started it
	// again (#1316), and what its home held before is what it holds, nothing having stopped.
	switch {
	case res.Workspace.CheckoutUnsaved:
		return refuse(agentRefusal(workspace.RemovalUnsaved, res.Workspace))
	case res.Workspace.CheckoutUnread:
		return refuse(agentRefusal(workspace.RemovalUnread, res.Workspace))
	case !res.Workspace.Stopped:
		// A STOP REQUESTED IS NOT A STOP PROVED: asked again, which finds the VMM and
		// freezes its checkout afresh, or finds it gone on this node's own stop.
		return nil
	}

	// RECORDED THOUGH THE PASS WAS CANCELLED: the node stopped the VMM, and only the claim
	// and the epochs fence the write.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
	defer cancel()

	if err := c.recordHome(recordCtx, ws.ID, cmp, home, target.Wire, res.Workspace); err != nil {
		return err
	}

	return c.alloc.DestroySavedStopped(recordCtx, ws.ID, ws.Epoch, cmp.ID, cmp.Epoch)
}

// agentRefusal is refused as its node answered it: its coding agent, which the removal's
// settle may have ended, started again, or left stopped, or never ended (#1316).
func agentRefusal(refused workspace.RemovalRefusal, res *nodeapi.WorkspaceResult) workspace.RemovalRefusal {
	switch {
	case refused == workspace.RemovalUnsaved && res.AgentNotRestarted:
		return workspace.RemovalUnsavedAgentStopped
	case refused == workspace.RemovalUnsaved && res.AgentRestarted:
		return workspace.RemovalUnsavedAgentRestarted
	case refused == workspace.RemovalUnread && res.AgentNotRestarted:
		return workspace.RemovalUnreadAgentStopped
	case refused == workspace.RemovalUnread && res.AgentRestarted:
		return workspace.RemovalUnreadAgentRestarted
	default:
		return refused
	}
}

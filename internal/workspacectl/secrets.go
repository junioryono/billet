package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// SecretSets opens a workspace's secrets: internal/app's, which holds the sealing ring
// a value opens under (#1008, ADR-043).
type SecretSets interface {
	// OpenWorkspaceSecrets is the workspace's resolved union, every value opened, a
	// value proved not to open left out and recorded refused. alloc.ErrSecretRefused is
	// a union refused whole, alloc.ErrWorkspaceRefused a workspace that receives none;
	// any other error is could-not-tell.
	OpenWorkspaceSecrets(ctx context.Context, workspaceID string) ([]workspacesecret.Delivered, error)
}

// maxSequenceHeal bounds how far a guest's word moves this process's count of its sets:
// the guest is root in its own VM, and a count it moved to the top would overflow.
const maxSequenceHeal = 1 << 20

// WithSecrets delivers each workspace its secrets, beside its repository token. Without
// it no workspace is delivered any.
func WithSecrets(s SecretSets) Option { return func(c *Controller) { c.secrets = s } }

// secretsDelivery is the set a delivery carries for ws's compute, beside its token: the
// workspace's union when proved says GitHub proved the owner may write (a token at hand
// for the compute, minted at most its renewal point ago), and the empty set otherwise,
// which removes what the guest held (ADR-043, "Who receives anything"). nil and ready is
// a delivery that carries no set: a controller that delivers none, a node below the
// wire that carries one, or a workspace that receives none. Not ready is could-not-tell,
// a key or a ledger that does not answer, on which nothing is sent and the guest keeps
// what it holds.
//
// NUMBERED UNDER THIS CONTROLLER'S CLAIM, after the read, so a set read later carries the
// higher identity and a successor's sets come after every one this controller sent.
func (c *Controller) secretsDelivery(ctx context.Context, ws workspace.Workspace, target nodeplane.WorkspaceTarget,
	st *computeTokens, proved bool,
) (*nodeapi.WorkspaceDelivery, bool) {
	if c.secrets == nil || target.Wire < nodeapi.VersionWorkspaceSecrets {
		return nil, true
	}

	epoch := c.alloc.ControllerEpoch()
	if epoch <= 0 {
		return nil, false
	}

	var entries []workspacesecret.Delivered

	refusedWhole := false

	if proved {
		opened, err := c.secrets.OpenWorkspaceSecrets(ctx, ws.ID)

		switch {
		case errors.Is(err, alloc.ErrWorkspaceRefused):
			// A WORKSPACE THAT RECEIVES NONE, by its own state: nothing is sent either way.
			return nil, true
		case errors.Is(err, alloc.ErrSecretRefused):
			// REFUSED WHOLE BY THE RULES: nothing of it is delivered, and what the guest held
			// is removed.
			c.log.Warn("a workspace's secrets are refused whole, so it is delivered none", "workspace", ws.ID,
				"error", err)

			refusedWhole = true
		case err != nil:
			c.log.Warn("could not open a workspace's secrets; its guest keeps what it holds", "workspace", ws.ID,
				"error", err)

			return nil, false
		default:
			entries = opened
		}

		// THE GUEST'S RULES, AND THE ENVIRONMENT'S BOUND, before anything is sent: a set the
		// guest would refuse is refused here, whole.
		if err := workspacesecret.CheckDelivered(entries); err != nil {
			c.log.Warn("a workspace's secrets are refused whole, so it is delivered none", "workspace", ws.ID,
				"error", err)

			entries, refusedWhole = nil, true
		}
	}

	st.secretsSequence++
	st.secretsRefusedWhole = refusedWhole

	// A SET WITH VALUES IN IT MAY BE HELD WHETHER OR NOT ITS ANSWER ARRIVES: the guest is no
	// longer proved cleared from the moment one is sent.
	if len(entries) > 0 {
		st.secretsCleared = false
	}

	set := &nodeapi.SecretSet{Epoch: epoch, Sequence: st.secretsSequence, Entries: make([]nodeapi.SecretEntry, 0,
		len(entries))}
	for _, e := range entries {
		set.Entries = append(set.Entries, nodeapi.SecretEntry{Target: string(e.Target), Name: e.Name,
			Value: nodeapi.NewSecretBytes(e.Value.Reveal())})
	}

	return &nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryWorkspaceSecrets, Secrets: set}, true
}

// secretsDelivered records what became of the set deliveries carried, once its node
// answered OK with res: in the audit by its names when the guest holds it, and in this
// process as whether the guest is cleared, so a refused owner's secrets are removed once
// and not at every pass. A guest that runs no receiver is said once; one that kept a set
// numbered after anything this controller could have sent is said every time, because
// every later set it is sent is refused the same way (a ledger restored behind it). A
// record that could not be written is said, and decides nothing.
func (c *Controller) secretsDelivered(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	st *computeTokens, deliveries nodeapi.WorkspaceDeliveries, res *nodeapi.WorkspaceResult,
) {
	for _, d := range deliveries {
		if d.Kind != nodeapi.DeliveryWorkspaceSecrets || d.Secrets == nil {
			continue
		}

		// A SET ANSWERED, WITH A TOKEN OR ALONE, IS NO LONGER OWED (#1380).
		st.setOwed = false

		switch {
		case res != nil && res.SecretsNotReceived:
			// THE GUEST DID NOT TAKE THE SET, its golden older than the receiver or than the
			// rules: its owner is shown why, naming the golden to rebuild, and an operator is
			// told once. NEVER PROVED CLEARED by it: a guest whose older rules refused this set
			// may still hold an earlier one, so a refused owner's removal is still sent, which
			// a guest that runs no receiver answers without being asked.
			c.recordSecretsRefusal(ctx, ws, workspace.SecretsGoldenPredates)

			if !st.secretsUnreceived {
				st.secretsUnreceived = true

				c.log.Warn("a workspace's golden was built from a guest image that cannot receive secrets, so the "+
					"workspace runs without its secrets until the golden is rebuilt from a newer image",
					"workspace", ws.ID, "golden", ws.GoldenID, "compute", cmp.ID)
			}

			continue
		case res != nil && res.SecretsHeld != nil:
			// A NEWER SET HELD, which may have values in it.
			st.secretsCleared = false

			// A SET OF THIS CLAIM'S, NEWER, numbers the next after it: this process's count
			// was behind its own earlier sets (a restart under the same claim never happens,
			// but a sequence lost is healed rather than refused again).
			if held := res.SecretsHeld.Sequence; res.SecretsHeld.Epoch == d.Secrets.Epoch &&
				held > st.secretsSequence && held-st.secretsSequence <= maxSequenceHeal {
				st.secretsSequence = held
			}

			if res.SecretsHeld.Epoch > d.Secrets.Epoch {
				c.log.Error("a workspace's guest holds a set of secrets numbered after this controller's claim, so "+
					"it keeps it in place of every set this controller sends: was the ledger restored behind it?",
					"workspace", ws.ID, "compute", cmp.ID, "held_epoch", res.SecretsHeld.Epoch,
					"claim_epoch", d.Secrets.Epoch)
			}

			continue
		}

		names := make([]string, 0, len(d.Secrets.Entries))
		for _, e := range d.Secrets.Entries {
			names = append(names, e.Target+" "+e.Name)
		}

		st.secretsCleared = len(names) == 0

		// WHAT ITS OWNER IS SHOWN FOLLOWS WHAT THE GUEST HOLDS: nothing to say once a set is
		// applied, unless it is the empty set in place of a union refused whole.
		why := workspace.SecretsRefusal("")
		if st.secretsRefusedWhole {
			why = workspace.SecretsRefusedWhole
		}

		c.recordSecretsRefusal(ctx, ws, why)

		if err := c.alloc.RecordSecretsDelivered(ctx, ws.ID, cmp.ID, d.Secrets.Epoch, d.Secrets.Sequence,
			names); err != nil {
			c.log.Warn("could not record a workspace's secrets as delivered", "workspace", ws.ID, "error", err)
		}
	}
}

// withdrawBlockedEvery is how often a removal no node can carry is said again.
const withdrawBlockedEvery = 10 * time.Minute

// withdrawSecrets delivers the empty set to a running workspace whose owner GitHub's
// latest word refused, with no token, until its guest is proved cleared: what it held is
// removed (ADR-043). Asked again at a pace of its own while it fails, and never on
// could-not-tell. A controller that started since does not know what the guest holds,
// and removes it once.
func (c *Controller) withdrawSecrets(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	target nodeplane.WorkspaceTarget, st *computeTokens,
) error {
	st.withdrawOwed, st.owedFromLedger = true, false

	if st.secretsCleared {
		st.withdrawOwed = false

		return nil
	}

	// A REMOVAL HELD ONLY BECAUSE ITS NODE COULD NOT CARRY ONE is tried as soon as it can,
	// never at the pace that said so (#1380).
	carriable := st.withdrawBlocked && target.Wire >= nodeapi.VersionWorkspaceSecrets
	if now := c.now(); now.Before(st.withdrawAt) && !carriable {
		return nil
	}

	// A NODE BELOW THE SECRETS' WIRE CANNOT BE ASKED TO CLEAR A GUEST, though a set an
	// earlier billet on it delivered may be held there (a node rolled back past 67): the
	// removal stays owed, and is said as an error at its pace until the node can carry
	// it, or the workspace ends.
	if c.secrets != nil && target.Wire < nodeapi.VersionWorkspaceSecrets {
		st.withdrawAt, st.withdrawBlocked = c.now().Add(withdrawBlockedEvery), true

		c.log.Error("a workspace whose owner GitHub refused runs on a node too old to be asked to remove its "+
			"secrets, which its guest may hold; upgrade the node or stop the workspace", "workspace", ws.ID,
			"compute", cmp.ID, "node", cmp.Node, "node_wire", target.Wire,
			"wire_needed", nodeapi.VersionWorkspaceSecrets)

		return nil
	}

	st.withdrawBlocked = false

	d, ready := c.secretsDelivery(ctx, ws, target, st, false)

	switch {
	case !ready:
		// A REMOVAL THAT CANNOT BE MADE NOW is asked again at its own pace, never twice in a
		// pass (#1380).
		st.withdrawAt = c.now().Add(st.wait(c.now()))

		return nil
	case d == nil:
		return nil
	}

	deliveries := nodeapi.WorkspaceDeliveries{*d}

	res, err := c.deliver(ctx, ws, cmp, deliveries)
	if err == nil && !res.OK {
		err = errors.New(scrubbed(res.Error, deliveries))
	}

	if err != nil {
		st.withdrawAt = c.now().Add(st.wait(c.now()))

		return fmt.Errorf("remove %s's secrets from its guest, its owner refused: %w", ws.ID, err)
	}

	c.secretsDelivered(ctx, ws, cmp, st, deliveries, res.Workspace)

	// A REMOVAL ANSWERED BUT NOT PROVED (a guest that kept a newer set, or runs no receiver)
	// is asked again at a pace of its own, never twice in one pass.
	if st.secretsCleared {
		st.withdrawOwed = false
	} else {
		st.withdrawAt = c.now().Add(st.wait(c.now()))
	}

	return nil
}

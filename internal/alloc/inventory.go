package alloc

import (
	"context"
	"errors"
	"fmt"

	"github.com/junioryono/billet/internal/workspace"
)

// ErrChargedElsewhere means an inventory a node reported names an instance the ledger
// charges to another node: a job's lease placed there, or a workspace's VMM.
var ErrChargedElsewhere = errors.New("alloc: a reported instance is charged to another node")

// ErrQuarantineUnresolved marks a ResolveQuarantineFor that failed inside its
// transaction, after the transaction had checked this controller's claim: the cleanup
// failed, and the authority to judge the inventory was established. Any other failure
// of it is that authority not established, which is could-not-tell (#1081).
var ErrQuarantineUnresolved = errors.New("alloc: the quarantine could not be resolved")

// InventoryLedger is what an inventory is judged against: the ledger's leases and its
// workspace computes, each charged to one host. The allocator is one; the node wire's
// stores are others.
type InventoryLedger interface {
	Lease(ctx context.Context, leaseID string) (*Lease, error)
	WorkspaceCompute(ctx context.Context, id string) (workspace.Compute, error)
}

// The allocator judges its own in-process reconciliations by it.
var _ InventoryLedger = (*Allocator)(nil)

// CheckInventoryPlacement keeps a node's observation from becoming authority over
// another host: an instance it reports that the ledger charges to another node refuses
// the whole inventory with ErrChargedElsewhere. A node destroys as an orphan only what
// an inventory this accepted listed, so a host registering under a name other than the
// one its compute is charged to destroys none of it (#1081). An instance the ledger
// charges to no one stays reportable, so orphaned compute stays visible; a read that
// fails is could-not-tell, never "not charged".
func CheckInventoryPlacement(ctx context.Context, node string, ids []string, ledger InventoryLedger) error {
	seen := make(map[string]struct{}, len(ids))

	for _, id := range ids {
		if _, duplicate := seen[id]; duplicate {
			continue
		}

		seen[id] = struct{}{}

		lease, err := ledger.Lease(ctx, id)

		switch {
		case err != nil && !errors.Is(err, ErrLeaseNotFound):
			return fmt.Errorf("alloc: could not verify reported lease %s: %w", id, err)
		case err != nil || lease == nil:
			// NO LEASE, which a store may also say with neither: the id may be a
			// workspace's VMM, which is never one.
			if err := checkComputePlacement(ctx, node, id, ledger); err != nil {
				return err
			}

			continue
		}

		placed := lease.Node
		if placed == "" {
			placed = lease.TargetNode
		}

		if placed != "" && placed != node {
			return fmt.Errorf("%w: reported lease %s belongs to node %q, not %q", ErrChargedElsewhere, id, placed,
				node)
		}
	}

	return nil
}

// checkComputePlacement holds a reported instance that is no lease to the workspace
// compute it may be. A VMM the ledger charges to another node is that node's, whatever
// this host can see: the same host registered under another name lists it, and only its
// owner's request ends a workspace's VMM. The way out named is the only safe one, since
// the VMM runs on this very host.
func checkComputePlacement(ctx context.Context, node, id string, ledger InventoryLedger) error {
	c, err := ledger.WorkspaceCompute(ctx, id)

	switch {
	case errors.Is(err, ErrComputeNotFound):
		return nil
	case err != nil:
		return fmt.Errorf("alloc: could not verify reported instance %s against the workspace computes: %w", id,
			err)
	case !c.Phase.Charged():
		return nil
	case c.Node == "":
		return fmt.Errorf("alloc: reported instance %s is a workspace compute the ledger charges to no node, so "+
			"whose it is cannot be told", id)
	case c.Node != node:
		return fmt.Errorf("%w: this host lists %s, the VMM of a %s the ledger charges to node %q, so it ran as %q "+
			"and reports as %q; set node.name back to %q, since as %q it would end that VMM as an orphan",
			ErrChargedElsewhere, id, c.Kind, c.Node, c.Node, node, c.Node, node)
	}

	return nil
}

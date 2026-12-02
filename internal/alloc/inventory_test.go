package alloc

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/workspace"
)

// AN INVENTORY NAMING ANOTHER NODE'S WORKSPACE COMPUTE IS REFUSED (#1081). A workspace's
// VMM is no lease, so the lease read answers it absent; the check reads it as the
// compute it is, from the ledger's own row, and holds a host reporting under another
// name to it until the compute is proved gone.
func TestAnInventoryNamingAnotherNodesWorkspaceComputeIsRefused(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	_, c := runningWorkspace(t, a, g, "held")

	err := CheckInventoryPlacement(ctx, "renamed", []string{"unknown", c.ID}, a)
	if !errors.Is(err, ErrChargedElsewhere) || !strings.Contains(err.Error(), `set node.name back to "`+wsHost+`"`) {
		t.Fatalf("an inventory naming %s's running workspace compute from another name answered %v, want "+
			"ErrChargedElsewhere naming its way out", wsHost, err)
	}

	// THE WIRE'S RECONCILIATION AND THE IN-PROCESS ONE ARE ONE JUDGEMENT.
	if _, err := a.Reconcile(ctx, "renamed", []string{c.ID}); !errors.Is(err, ErrChargedElsewhere) {
		t.Fatalf("an in-process reconciliation naming another node's compute answered %v, want "+
			"ErrChargedElsewhere", err)
	}

	// ITS OWN HOST REPORTS IT, and an id the ledger charges to no one stays reportable.
	if err := CheckInventoryPlacement(ctx, wsHost, []string{"unknown", c.ID}, a); err != nil {
		t.Fatalf("the compute's own host reporting it was refused: %v", err)
	}

	// PROVED GONE, the compute is charged to no one, and a list naming it is accepted.
	current, err := a.WorkspaceCompute(ctx, c.ID)
	if err != nil {
		t.Fatalf("read the compute: %v", err)
	}

	if err := a.MarkComputeGone(ctx, c.ID, current.Epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := CheckInventoryPlacement(ctx, "renamed", []string{c.ID}, a); err != nil {
		t.Fatalf("an inventory naming a compute proved gone was refused: %v", err)
	}
}

// A RESOLUTION REFUSED FOR A LOST CLAIM IS NOT A CLEANUP THAT FAILED (#1081): only a
// failure inside the resolver's transaction, after the claim was checked, carries
// ErrQuarantineUnresolved, which the plane alone treats as best effort.
func TestALostClaimIsNotAQuarantineLeftUnresolved(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	db, admin := openTestLedgerPair(t, true)

	a, err := New(db, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := db.ClaimController(ctx, "incumbent", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); err != nil {
		t.Fatalf("ClaimController: %v", err)
	}

	epoch, err := a.RegisterNode(ctx, testRegistration("host-a", config.ProviderDocker))
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if _, err := a.ResolveQuarantineFor(ctx, "host-a", nil, epoch); err != nil {
		t.Fatalf("a resolution under the claim: %v", err)
	}

	// THE CLEANUP FAILS INSIDE THE TRANSACTION, the claim checked: the table its record
	// of the inventory goes to is gone, as a damaged ledger would leave it.
	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DROP TABLE node_inventory`)

		return err
	}); err != nil {
		t.Fatalf("make the inventory record unwritable: %v", err)
	}

	freed, err := a.ResolveQuarantineFor(ctx, "host-a", nil, epoch)
	if !errors.Is(err, ErrQuarantineUnresolved) || freed != 0 {
		t.Fatalf("a resolution whose own transaction failed answered %d, %v; want ErrQuarantineUnresolved",
			freed, err)
	}

	ledgertest.StageSuccessor(t, admin, "successor")

	freed, err = a.ResolveQuarantineFor(ctx, "host-a", nil, epoch)
	if !errors.Is(err, state.ErrLeadershipLost) || errors.Is(err, ErrQuarantineUnresolved) || freed != 0 {
		t.Fatalf("a resolution after the claim was lost answered %d, %v; want ErrLeadershipLost alone", freed, err)
	}
}

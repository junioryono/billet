package alloc

import (
	"errors"
	"strings"
	"testing"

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

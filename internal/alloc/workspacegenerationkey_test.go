package alloc

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/workspace"
)

// A DESTROYED WORKSPACE'S GENERATIONS NEVER OPEN AGAIN (#514): its generation key is
// shredded in the transaction that destroys it, and the shred is audited; another
// workspace's key is untouched, and a workspace never suspended records no shred.
func TestADestroyedWorkspacesGenerationKeyIsShreddedWithIt(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ring, _, _ := keyed(t, a)
	g := publishedGolden(t, a, epoch)

	if workspaceGenerationsDomain != string(sealing.DomainWorkspaceGenerations) {
		t.Fatalf("alloc shreds generation keys under %q and sealing makes them under %q", workspaceGenerationsDomain,
			sealing.DomainWorkspaceGenerations)
	}

	destroy := func(t *testing.T, ws workspace.Workspace, c workspace.Compute) {
		t.Helper()

		if err := a.RequestWorkspace(t.Context(), ws.ID, workspace.RequestDestroy, "test"); err != nil {
			t.Fatalf("RequestWorkspace: %v", err)
		}

		if err := a.BeginDestroy(t.Context(), ws.ID, wsOf(t, a, ws.ID).Epoch); err != nil {
			t.Fatalf("BeginDestroy: %v", err)
		}

		if err := a.MarkComputeRefused(t.Context(), c.ID, c.Epoch, "never started", false); err != nil {
			t.Fatalf("MarkComputeRefused: %v", err)
		}

		if err := a.FinishDestroy(t.Context(), ws.ID, wsOf(t, a, ws.ID).Epoch, workspace.DestroyDiscarded); err != nil {
			t.Fatalf("FinishDestroy: %v", err)
		}
	}

	shreds := func(t *testing.T, owner string) int {
		t.Helper()

		events, err := a.SealingEvents(t.Context(), 100)
		if err != nil {
			t.Fatalf("SealingEvents: %v", err)
		}

		n := 0

		for _, e := range events {
			if e.Kind == SealingEventShred && e.Domain == workspaceGenerationsDomain && e.Owner == owner {
				n++
			}
		}

		return n
	}

	suspended, c := createWorkspace(t, a, g, "suspended")
	kept, _ := createWorkspace(t, a, g, "kept")
	never, neverCompute := createWorkspace(t, a, g, "never")

	for _, ws := range []workspace.Workspace{suspended, kept} {
		if _, err := dataKeyFor(t, a, ring, workspaceGenerationsDomain, ws.ID); err != nil {
			t.Fatalf("make %s's generation key: %v", ws.Name, err)
		}
	}

	destroy(t, suspended, c)

	if _, err := a.ExistingDataKey(t.Context(), workspaceGenerationsDomain, suspended.ID); !errors.Is(err,
		ErrNoDataKey) {
		t.Errorf("a destroyed workspace's generation key is still there: %v", err)
	}

	if got := shreds(t, suspended.ID); got != 1 {
		t.Errorf("the shred was audited %d times, want once", got)
	}

	if _, err := a.ExistingDataKey(t.Context(), workspaceGenerationsDomain, kept.ID); err != nil {
		t.Errorf("another workspace's generation key went with it: %v", err)
	}

	// NO OTHER MOVE DESTROYS ONE, so nothing destroys a workspace and keeps its key: from
	// destroying, which the state machine lets reach destroyed, a plain move is refused, and
	// the key is still there for FinishDestroy to shred.
	if err := a.RequestWorkspace(t.Context(), kept.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	if err := a.BeginDestroy(t.Context(), kept.ID, wsOf(t, a, kept.ID).Epoch); err != nil {
		t.Fatalf("BeginDestroy: %v", err)
	}

	if got := wsOf(t, a, kept.ID).State; got != workspace.StateDestroying {
		t.Fatalf("the workspace is %s, want destroying", got)
	}

	if err := a.MoveWorkspace(t.Context(), WorkspaceChange{ID: kept.ID, Epoch: wsOf(t, a, kept.ID).Epoch,
		To: workspace.StateDestroyed}); !errors.Is(err, ErrBadTransition) {
		t.Errorf("a plain move from destroying to destroyed answered %v, want ErrBadTransition", err)
	}

	if _, err := a.ExistingDataKey(t.Context(), workspaceGenerationsDomain, kept.ID); err != nil {
		t.Errorf("the refused move lost the workspace's key: %v", err)
	}

	// AND NO KEY IS RECORDED FOR ONE BEING DESTROYED, judged where the key is recorded.
	if _, err := dataKeyFor(t, a, ring, workspaceGenerationsDomain, suspended.ID); !errors.Is(err,
		ErrSealingKeyRefused) {
		t.Errorf("a destroyed workspace was recorded a key (%v), want ErrSealingKeyRefused", err)
	}

	destroy(t, never, neverCompute)

	if got := shreds(t, never.ID); got != 0 {
		t.Errorf("a workspace never suspended recorded %d shreds", got)
	}
}

// A SUSPEND IS REFUSED ON A DEPLOYMENT WITH NO SEALING KEY (#514), at its request: it could
// never be carried out, since nothing is written in the clear; and is taken once a key is
// made.
func TestASuspendIsRefusedWhereNothingCanSealIt(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ws, _ := runningWorkspace(t, a, publishedGolden(t, a, epoch), "unsealed")

	if err := a.RequestWorkspace(t.Context(), ws.ID, workspace.RequestSuspend, "test"); !errors.Is(err,
		ErrWorkspaceRefused) || !strings.Contains(err.Error(), "no sealing key") {
		t.Fatalf("a suspend on a deployment with no sealing key answered %v, want refused naming the key", err)
	}

	keyed(t, a)

	if err := a.RequestWorkspace(t.Context(), ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("a suspend once a sealing key is made answered %v", err)
	}
}

// A SUSPEND AN EARLIER BILLET RECORDED ON A LEDGER WITH NO SEALING KEY IS ANSWERED, NEVER
// HELD (#514): its begin refuses it and answers the request in one transaction, so the
// workspace runs on with nothing outstanding, and nothing is begun.
func TestAnUnsealableSuspendRecordedEarlierIsAnsweredWhenBegun(t *testing.T) {
	a, epoch := newWorkspaceAllocator(t)
	ws, _ := runningWorkspace(t, a, publishedGolden(t, a, epoch), "recorded-earlier")

	// RECORDED AS AN EARLIER BILLET'S REQUEST WAS, with no sealing key asked for.
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET request = $1 WHERE id = $2`,
			string(workspace.RequestSuspend), ws.ID)

		return err
	}); err != nil {
		t.Fatalf("record the request: %v", err)
	}

	if _, err := a.BeginSuspend(t.Context(), ws.ID, wsOf(t, a, ws.ID).Epoch); !errors.Is(err, ErrWorkspaceRefused) ||
		!strings.Contains(err.Error(), "no sealing key") {
		t.Fatalf("a suspend begun with no sealing key answered %v, want refused naming the key", err)
	}

	got := wsOf(t, a, ws.ID)
	if got.State != workspace.StateRunning || got.Request != workspace.RequestNone {
		t.Fatalf("the workspace is %s with request %q, want running with none outstanding", got.State, got.Request)
	}

	if gens, err := a.Generations(t.Context(), ws.ID); err != nil || len(gens) != 0 {
		t.Fatalf("the refused suspend left %d generations (%v)", len(gens), err)
	}
}

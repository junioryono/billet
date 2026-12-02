package app

import (
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// A GUARDED REMOVAL (#1039) IS CARRIED OUT ONLY ON A SAVED CHECKOUT: the controller asks
// its node for the removal on a saved checkout, never a plain destroy, only of a process
// that reads one, and begins the destroy on the node's proof.
func TestAGuardedRemovalIsCarriedOutOnASavedCheckout(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)
	destroys := wire.count(nodeapi.CommandWorkspaceDestroy)

	if err := a.RequestRemoval(ctx, ws.ID, "octocat", true); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	if err := ctl.Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	if n := wire.count(nodeapi.CommandWorkspaceDestroySaved); n != 1 {
		t.Fatalf("the node was asked %d removals on a saved checkout, want 1", n)
	}

	if n := wire.count(nodeapi.CommandWorkspaceDestroy) - destroys; n != 0 {
		t.Fatalf("a guarded removal was carried out as %d plain destroys", n)
	}

	wire.mu.Lock()
	floor := wire.floors[nodeapi.CommandWorkspaceDestroySaved]
	wire.mu.Unlock()

	if floor != nodeapi.VersionWorkspaceCheckout {
		t.Fatalf("the removal was dispatched with floor %d, want %d", floor, nodeapi.VersionWorkspaceCheckout)
	}

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || (got.State != workspace.StateDestroying && got.State != workspace.StateDestroyed) {
		t.Fatalf("a saved removal left the workspace %s (%v)", got.State, err)
	}

	cmp, err := a.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil || cmp.Phase != workspace.PhaseGone || cmp.GoneProof != workspace.ProofTeardownStopped {
		t.Fatalf("a saved removal left its compute %s on %q (%v)", cmp.Phase, cmp.GoneProof, err)
	}
}

// A CHECKOUT THAT HOLDS WORK, OR CANNOT BE READ, REFUSES ITS REMOVAL when it is carried out:
// the workspace runs on, its request cleared and why recorded, and no destroy is asked.
func TestARemovalRefusedAtItsNodeLeavesTheWorkspaceRunning(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		answer nodeapi.WorkspaceResult
		want   workspace.RemovalRefusal
	}{
		"unsaved": {answer: nodeapi.WorkspaceResult{CheckoutUnsaved: true}, want: workspace.RemovalUnsaved},
		"unread":  {answer: nodeapi.WorkspaceResult{CheckoutUnread: true}, want: workspace.RemovalUnread},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			ctl, a, wire := controllerOver(t)
			ws := runningWorkspace(t, ctl, a)
			destroys := wire.count(nodeapi.CommandWorkspaceDestroy)
			wire.removal = &tc.answer

			if err := a.RequestRemoval(ctx, ws.ID, "octocat", true); err != nil {
				t.Fatalf("RequestRemoval: %v", err)
			}

			if err := ctl.Pass(ctx); err != nil {
				t.Fatalf("Pass: %v", err)
			}

			got, err := a.Workspace(ctx, ws.ID)
			if err != nil || got.State != workspace.StateRunning || got.Request != workspace.RequestNone ||
				got.RemovalRefusal != tc.want {
				t.Fatalf("a refused removal left %s, request %q, refusal %q (%v)", got.State, got.Request,
					got.RemovalRefusal, err)
			}

			if n := wire.count(nodeapi.CommandWorkspaceDestroy) - destroys; n != 0 {
				t.Fatalf("a refused removal asked %d destroys", n)
			}

			// AND THE NEXT PASS ASKS NOTHING MORE: the request is gone.
			before := wire.count(nodeapi.CommandWorkspaceDestroySaved)

			if err := ctl.Pass(ctx); err != nil {
				t.Fatalf("Pass: %v", err)
			}

			if n := wire.count(nodeapi.CommandWorkspaceDestroySaved); n != before {
				t.Fatalf("a refused removal was asked again: %d to %d", before, n)
			}
		})
	}
}

// A REMOVAL THE NODE DID NOT ANSWER, OR ANSWERED WITHOUT A PROOF, IS ASKED AGAIN, the
// workspace running and its guarded request standing.
func TestAnUnansweredRemovalIsAskedAgain(t *testing.T) {
	t.Parallel()

	for name, configure := range map[string]func(*scriptedWire){
		"no answer":    func(w *scriptedWire) { w.removalFails = true },
		"a stop asked": func(w *scriptedWire) { w.removal = &nodeapi.WorkspaceResult{} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			ctl, a, wire := controllerOver(t)
			ws := runningWorkspace(t, ctl, a)
			destroys := wire.count(nodeapi.CommandWorkspaceDestroy)

			if err := a.RequestRemoval(ctx, ws.ID, "octocat", true); err != nil {
				t.Fatalf("RequestRemoval: %v", err)
			}

			wire.mu.Lock()
			configure(wire)
			wire.mu.Unlock()

			// EACH PASS FAILS ON THE ANSWER IT DID NOT GET: what it asked is what is counted,
			// once a pass.
			for pass := range 2 {
				if err := ctl.Pass(ctx); err != nil {
					t.Logf("the pass: %v", err)
				}

				if n := wire.count(nodeapi.CommandWorkspaceDestroySaved); n != pass+1 {
					t.Fatalf("an unanswered removal was asked %d times by pass %d, want once a pass", n, pass+1)
				}
			}

			got, err := a.Workspace(ctx, ws.ID)
			if err != nil || got.State != workspace.StateRunning || !got.GuardedRemoval() {
				t.Fatalf("an unanswered removal left %s, guarded %v (%v)", got.State, got.GuardedRemoval(), err)
			}

			if n := wire.count(nodeapi.CommandWorkspaceDestroy) - destroys; n != 0 {
				t.Fatalf("an unanswered removal asked %d plain destroys", n)
			}
		})
	}
}

// A HOST WHOSE BILLET CANNOT READ A CHECKOUT REFUSES THE REMOVAL rather than carry it out
// unread, and is never asked.
func TestARemovalOnAHostThatCannotReadACheckoutIsRefused(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)
	destroys := wire.count(nodeapi.CommandWorkspaceDestroy)

	if err := a.RequestRemoval(ctx, ws.ID, "octocat", true); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspaceCheckout - 1}
	wire.mu.Unlock()

	if err := ctl.Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateRunning || got.RemovalRefusal != workspace.RemovalUnread {
		t.Fatalf("a removal on an older host left %s, refusal %q (%v)", got.State, got.RemovalRefusal, err)
	}

	if n := wire.count(nodeapi.CommandWorkspaceDestroySaved) + wire.count(nodeapi.CommandWorkspaceDestroy) - destroys; n != 0 {
		t.Fatalf("an older host was asked %d removals", n)
	}
}

// A WORKSPACE THAT IS NOT RUNNING WHEN ITS GUARDED REMOVAL IS CARRIED OUT has no guest to
// ask, and the removal is refused, never carried out unread.
func TestAGuardedRemovalOfAWorkspaceNoLongerRunningIsRefused(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	ctl, a, wire := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	if err := a.RequestRemoval(ctx, ws.ID, "octocat", true); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	cmp, err := a.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		t.Fatal(err)
	}

	if err := a.MarkComputeGone(ctx, cmp.ID, cmp.Epoch, workspace.ProofInventoryAbsent, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	if err := ctl.Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	got, err := a.Workspace(ctx, ws.ID)
	if err != nil || got.State != workspace.StateNeedsRecovery || got.Request != workspace.RequestNone ||
		got.RemovalRefusal != workspace.RemovalNotRunning {
		t.Fatalf("a removal of a workspace that needs recovery left %s, request %q, refusal %q (%v)", got.State,
			got.Request, got.RemovalRefusal, err)
	}

	if n := wire.count(nodeapi.CommandWorkspaceDestroySaved); n != 0 {
		t.Fatalf("a workspace with no VMM was asked %d removals", n)
	}

	// A REMOVAL WITH DISCARD still ends it.
	if err := a.RequestRemoval(ctx, ws.ID, "octocat", false); err != nil {
		t.Fatalf("RequestRemoval with discard: %v", err)
	}

	if err := ctl.Pass(ctx); err != nil {
		t.Fatalf("Pass: %v", err)
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || !got.State.Terminal() && got.State != workspace.StateDestroying {
		t.Fatalf("a removal with discard left %s (%v)", got.State, err)
	}
}

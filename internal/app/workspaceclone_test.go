package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// cloneOf is what the ledger says became of ws's clone.
func cloneOf(t *testing.T, a *alloc.Allocator, id string) (workspace.CloneState, workspace.CloneRefusal) {
	t.Helper()

	ws, err := a.Workspace(t.Context(), id)
	if err != nil {
		t.Fatalf("read workspace %s: %v", id, err)
	}

	return ws.Clone, ws.CloneRefusal
}

// cloneController is tokenController whose host speaks the clone's wire.
func cloneController(t *testing.T) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire, *tokenClock) {
	t.Helper()

	ctl, a, wire, _, clock := tokenController(t)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspaceClone}
	wire.mu.Unlock()

	return ctl, a, wire, clock
}

// clonesSent is every clone a launch carried, in order.
func (w *scriptedWire) clonesSent() []*nodeapi.WorkspaceClone {
	w.mu.Lock()
	defer w.mu.Unlock()

	var out []*nodeapi.WorkspaceClone

	for idx := range w.asked {
		if c := &w.asked[idx]; c.Kind == nodeapi.CommandWorkspaceLaunch {
			out = append(out, c.Workspace.Clone)
		}
	}

	return out
}

// A CREATE'S LAUNCH ASKS ITS GUEST TO CLONE, AND EACH PASS ASKS WHAT BECAME OF IT UNTIL THE
// GUEST SAYS (#1150): an answer with no outcome leaves it pending, a host is asked at most
// once each find interval, and the outcome the guest gives is recorded and asked no more.
func TestACreatesCloneIsAskedAndWhatBecameOfItRecordedOnce(t *testing.T) {
	t.Parallel()

	ctl, a, wire, clock := cloneController(t)
	ws := runningWorkspace(t, ctl, a)

	if sent := wire.clonesSent(); len(sent) == 0 || sent[0] == nil || sent[0].Ref != "" {
		t.Fatalf("the create's launch carried %v, want a clone of the default branch", sent)
	}

	if state, _ := cloneOf(t, a, ws.ID); state != workspace.ClonePending {
		t.Fatalf("the clone is %q with no answer yet, want pending", state)
	}

	asked := wire.count(nodeapi.CommandWorkspaceClone)
	if asked == 0 {
		t.Fatal("the running workspace's host was never asked what became of its clone")
	}

	passes(t, ctl, 3)

	if got := wire.count(nodeapi.CommandWorkspaceClone); got != asked {
		t.Errorf("the host was asked %d more times within one find interval", got-asked)
	}

	wire.mu.Lock()
	wire.clone = &nodeapi.CloneOutcome{State: "refused", Reason: "ref_not_found"}
	wire.mu.Unlock()

	clock.advance(time.Minute)
	passes(t, ctl, 1)

	if state, why := cloneOf(t, a, ws.ID); state != workspace.CloneRefused || why != workspace.CloneRefNotFound {
		t.Fatalf("the clone is %q/%q after the guest refused it, want refused/ref_not_found", state, why)
	}

	settled := wire.count(nodeapi.CommandWorkspaceClone)

	clock.advance(time.Minute)
	passes(t, ctl, 2)

	if got := wire.count(nodeapi.CommandWorkspaceClone); got != settled {
		t.Errorf("a settled clone was asked about %d more times", got-settled)
	}

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateRunning {
		t.Errorf("a refused clone left the workspace %s (%v), want it running", got.State, err)
	}
}

// AN ANSWER NO GUEST OF THIS BILLET'S GIVES IS COULD-NOT-TELL, and the clone stays
// pending; a golden older than the clone is said so, naming nothing the guest wrote.
func TestAClonesAnswerIsRecordedOnlyWhole(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		answer    nodeapi.CloneOutcome
		wantState workspace.CloneState
		wantWhy   workspace.CloneRefusal
	}{
		"a reason the guest has not":  {nodeapi.CloneOutcome{State: "refused", Reason: "fatal: auth"}, workspace.ClonePending, ""},
		"cloned at no commit":         {nodeapi.CloneOutcome{State: "cloned"}, workspace.ClonePending, ""},
		"still pending":               {nodeapi.CloneOutcome{State: "pending"}, workspace.ClonePending, ""},
		"cloned":                      {nodeapi.CloneOutcome{State: "cloned", Commit: strings.Repeat("ab", 20)}, workspace.CloneCloned, ""},
		"a golden older than a clone": {nodeapi.CloneOutcome{GoldenPredates: true}, workspace.CloneRefused, workspace.CloneGoldenPredates},
		"a VMM never asked":           {nodeapi.CloneOutcome{NotAsked: true}, workspace.CloneRefused, workspace.CloneHostPredates},
	} {
		ctl, a, wire, clock := cloneController(t)

		wire.mu.Lock()
		wire.clone = &c.answer
		wire.mu.Unlock()

		ws := runningWorkspace(t, ctl, a)

		clock.advance(time.Minute)
		passes(t, ctl, 1)

		if state, why := cloneOf(t, a, ws.ID); state != c.wantState || why != c.wantWhy {
			t.Errorf("%s: the clone is %q/%q, want %q/%q", name, state, why, c.wantState, c.wantWhy)
		}
	}
}

// A HOST BELOW THE CLONE'S WIRE STARTS THE CREATE WITHOUT ONE, AND IS NEVER ASKED: its
// workspace says its host predates the clone.
func TestACreateOnAHostBelowTheClonesWireSaysItsHostPredatesIt(t *testing.T) {
	t.Parallel()

	ctl, a, wire, _, clock := tokenController(t)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspaceClone - 1}
	wire.mu.Unlock()

	ws := runningWorkspace(t, ctl, a)

	for _, sent := range wire.clonesSent() {
		if sent != nil {
			t.Fatalf("a launch to a host below the clone's wire carried %+v", sent)
		}
	}

	clock.advance(time.Minute)
	passes(t, ctl, 2)

	if state, why := cloneOf(t, a, ws.ID); state != workspace.CloneRefused || why != workspace.CloneHostPredates {
		t.Errorf("the clone is %q/%q, want refused/host_predates", state, why)
	}

	if got := wire.count(nodeapi.CommandWorkspaceClone); got != 0 {
		t.Errorf("a host below the clone's wire was asked %d times what became of a clone", got)
	}
}

// A REF THE GUEST'S GRAMMAR REFUSES IS REFUSED AT THE CREATE, before anything is recorded.
func TestACreateNamingARefGitRefusesIsRefused(t *testing.T) {
	t.Parallel()

	ctl, a, _, _, _ := tokenController(t)

	_, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: "flagged", By: "test",
		Ref: "--upload-pack=touch",
	})
	if !errors.Is(err, alloc.ErrWorkspaceRefused) {
		t.Fatalf("a create naming a ref git reads as a flag = %v, want ErrWorkspaceRefused", err)
	}

	if open, err := a.OpenWorkspaces(t.Context()); err != nil || len(open) != 0 {
		t.Errorf("a refused create recorded %d workspaces (%v)", len(open), err)
	}
}

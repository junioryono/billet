package alloc

import (
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/workspace"
)

// A GUARDED REMOVAL (#1039) IS TAKEN ONLY BY A RUNNING WORKSPACE WITH NOTHING ELSE ASKED,
// so one refused when it is carried out never took a suspend or a resume down with it.
func TestAGuardedRemovalIsRecordedOnlyOnARunningWorkspaceWithNothingElseAsked(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a) // a deployment that suspends has a sealing key (#514)
	g := publishedGolden(t, a, epoch)

	starting, _ := createWorkspace(t, a, g, "starting")
	if err := a.RequestRemoval(ctx, starting.ID, "octocat", true); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("a guarded removal of a workspace still starting answered %v, want a refusal", err)
	}

	asked, _ := runningWorkspace(t, a, g, "asked")
	if err := a.RequestWorkspace(ctx, asked.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("RequestWorkspace: %v", err)
	}

	if err := a.RequestRemoval(ctx, asked.ID, "octocat", true); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("a guarded removal over an outstanding suspend answered %v, want a refusal", err)
	}

	if got := wsOf(t, a, asked.ID); got.Request != workspace.RequestSuspend {
		t.Fatalf("a refused guarded removal left the request %q, want the suspend", got.Request)
	}

	ws, _ := runningWorkspace(t, a, g, "guarded")
	if err := a.RequestRemoval(ctx, ws.ID, "octocat", true); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	first := wsOf(t, a, ws.ID)
	if !first.GuardedRemoval() || first.State != workspace.StateRunning {
		t.Fatalf("a guarded removal recorded %+v", first)
	}

	if err := a.RequestRemoval(ctx, ws.ID, "hubot", true); err != nil {
		t.Fatalf("the same guarded removal again: %v", err)
	}

	if again := wsOf(t, a, ws.ID); again.Epoch != first.Epoch || again.RequestedBy != "octocat" {
		t.Fatalf("the same guarded removal again moved the record: epoch %d to %d, by %q", first.Epoch,
			again.Epoch, again.RequestedBy)
	}

	// A GUARDED REMOVAL IS BEGUN ONLY BY ITS PROOF, never as a plain destroy.
	if err := a.BeginDestroy(ctx, ws.ID, first.Epoch); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("BeginDestroy of a guarded removal answered %v, want a refusal", err)
	}

	if got := wsOf(t, a, ws.ID); got.State != workspace.StateRunning {
		t.Fatalf("a refused BeginDestroy left the workspace %s", got.State)
	}
}

// AN UNGUARDED REMOVAL OUTRANKS A GUARDED ONE NOT YET UNDER WAY, and a guarded one asked
// over an unguarded one is that one.
func TestAnUnguardedRemovalLiftsAGuard(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := runningWorkspace(t, a, g, "lifted")

	if err := a.RequestRemoval(ctx, ws.ID, "octocat", true); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	guarded := wsOf(t, a, ws.ID)

	if err := a.RequestRemoval(ctx, ws.ID, "octocat", false); err != nil {
		t.Fatalf("a removal with discard over a guarded one: %v", err)
	}

	lifted := wsOf(t, a, ws.ID)
	if lifted.GuardedRemoval() || lifted.Request != workspace.RequestDestroy || lifted.Epoch == guarded.Epoch {
		t.Fatalf("a removal with discard over a guarded one left guarded %v, request %q, epoch %d (was %d)",
			lifted.GuardedRemoval(), lifted.Request, lifted.Epoch, guarded.Epoch)
	}

	if err := a.RequestRemoval(ctx, ws.ID, "octocat", true); err != nil {
		t.Fatalf("a guarded removal over one with discard: %v", err)
	}

	if again := wsOf(t, a, ws.ID); again.GuardedRemoval() || again.Epoch != lifted.Epoch {
		t.Fatalf("a guarded removal over one with discard put the guard back: guarded %v, epoch %d (was %d)",
			again.GuardedRemoval(), again.Epoch, lifted.Epoch)
	}

	if err := a.BeginDestroy(ctx, ws.ID, lifted.Epoch); err != nil {
		t.Fatalf("BeginDestroy of an unguarded removal: %v", err)
	}
}

// A REMOVAL REFUSED WHEN IT IS CARRIED OUT leaves the workspace running as it was, its
// VMM charged, its request cleared and its refusal recorded until a removal is asked
// again.
func TestARefusedRemovalLeavesTheWorkspaceRunningAndSaysWhy(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, c := runningWorkspace(t, a, g, "refused")
	used := usedOf(t, a)

	if err := a.RefuseRemoval(ctx, ws.ID, ws.Epoch, workspace.RemovalUnsaved); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("refusing a removal never asked answered %v, want a refusal", err)
	}

	if err := a.RequestRemoval(ctx, ws.ID, "octocat", true); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	guarded := wsOf(t, a, ws.ID)

	if err := a.RefuseRemoval(ctx, ws.ID, guarded.Epoch, "because"); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("a reason outside the set answered %v, want a refusal", err)
	}

	if err := a.RefuseRemoval(ctx, ws.ID, guarded.Epoch-1, workspace.RemovalUnsaved); !errors.Is(err, ErrFenced) {
		t.Fatalf("a refusal read at an older epoch answered %v, want ErrFenced", err)
	}

	if err := a.RefuseRemoval(ctx, ws.ID, guarded.Epoch, workspace.RemovalUnsaved); err != nil {
		t.Fatalf("RefuseRemoval: %v", err)
	}

	got := wsOf(t, a, ws.ID)
	if got.State != workspace.StateRunning || got.Request != workspace.RequestNone || got.GuardedRemoval() ||
		got.RemovalRefusal != workspace.RemovalUnsaved || got.CurrentCompute != c.ID {
		t.Fatalf("a refused removal left %+v", got)
	}

	if cmp, err := a.WorkspaceCompute(ctx, c.ID); err != nil || cmp.Phase != workspace.PhaseRunning {
		t.Fatalf("a refused removal moved its VMM's compute to %s (%v)", cmp.Phase, err)
	}

	if now := usedOf(t, a); now != used {
		t.Fatalf("a refused removal changed what is charged: %+v to %+v", used, now)
	}

	// A REMOVAL ASKED AGAIN forgets the last refusal.
	if err := a.RequestRemoval(ctx, ws.ID, "octocat", true); err != nil {
		t.Fatalf("RequestRemoval again: %v", err)
	}

	if again := wsOf(t, a, ws.ID); again.RemovalRefusal != "" || !again.GuardedRemoval() {
		t.Fatalf("a removal asked again left refusal %q, guarded %v", again.RemovalRefusal, again.GuardedRemoval())
	}
}

// A SAVED REMOVAL BEGINS ITS DESTROY AND RELEASES ITS VMM ON THE NODE'S PROOF, in one
// transaction fenced on both epochs.
func TestASavedRemovalBeginsTheDestroyAndReleasesItsVMMOnTheProof(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, c := runningWorkspace(t, a, g, "saved")
	empty := usedOf(t, a)

	if err := a.DestroySavedStopped(ctx, ws.ID, ws.Epoch, c.ID, c.Epoch); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("a removal never asked was carried out: %v", err)
	}

	if err := a.RequestRemoval(ctx, ws.ID, "octocat", true); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	guarded := wsOf(t, a, ws.ID)

	if err := a.DestroySavedStopped(ctx, ws.ID, guarded.Epoch, c.ID, c.Epoch-1); !errors.Is(err, ErrFenced) {
		t.Fatalf("a proof about an older compute answered %v, want ErrFenced", err)
	}

	if got := wsOf(t, a, ws.ID); got.State != workspace.StateRunning || got.Epoch != guarded.Epoch {
		t.Fatalf("a fenced proof moved the workspace to %s at epoch %d", got.State, got.Epoch)
	}

	if err := a.DestroySavedStopped(ctx, ws.ID, guarded.Epoch, c.ID, c.Epoch); err != nil {
		t.Fatalf("DestroySavedStopped: %v", err)
	}

	got := wsOf(t, a, ws.ID)
	if got.State != workspace.StateDestroying || got.Request != workspace.RequestDestroy {
		t.Fatalf("a saved removal left the workspace %s with request %q", got.State, got.Request)
	}

	cmp, err := a.WorkspaceCompute(ctx, c.ID)
	if err != nil || cmp.Phase != workspace.PhaseGone || cmp.GoneProof != workspace.ProofTeardownStopped {
		t.Fatalf("a saved removal left its compute %s on %q (%v)", cmp.Phase, cmp.GoneProof, err)
	}

	if now := usedOf(t, a); now.VCPU >= empty.VCPU {
		t.Fatalf("a saved removal's VMM is still charged: %+v, was %+v", now, empty)
	}
}

// A GUARDED REMOVAL'S FENCES: a proof read at an older workspace epoch, or about a compute
// the workspace does not run, begins nothing; a refusal is not recorded against a workspace
// already being destroyed; and no move but its proof begins its destroy.
func TestAGuardedRemovalIsBegunOnlyOnItsOwnProof(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, c := runningWorkspace(t, a, g, "fenced")
	other, otherCompute := runningWorkspace(t, a, g, "other")

	if err := a.RequestRemoval(ctx, ws.ID, "octocat", true); err != nil {
		t.Fatalf("RequestRemoval: %v", err)
	}

	guarded := wsOf(t, a, ws.ID)

	if err := a.DestroySavedStopped(ctx, ws.ID, guarded.Epoch-1, c.ID, c.Epoch); !errors.Is(err, ErrFenced) {
		t.Fatalf("a proof read at an older workspace epoch answered %v, want ErrFenced", err)
	}

	if err := a.DestroySavedStopped(ctx, ws.ID, guarded.Epoch, otherCompute.ID, otherCompute.Epoch); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Fatalf("a proof about another workspace's compute answered %v, want a refusal", err)
	}

	if err := a.MoveWorkspace(ctx, WorkspaceChange{ID: ws.ID, Epoch: guarded.Epoch,
		To: workspace.StateDestroying}); !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("a plain move of a guarded removal to destroying answered %v, want a refusal", err)
	}

	if got := wsOf(t, a, ws.ID); got.State != workspace.StateRunning || got.Epoch != guarded.Epoch {
		t.Fatalf("a refused proof or move left the workspace %s at epoch %d", got.State, got.Epoch)
	}

	if got := wsOf(t, a, other.ID); got.State != workspace.StateRunning {
		t.Fatalf("a proof about its compute moved the other workspace to %s", got.State)
	}

	if err := a.DestroySavedStopped(ctx, ws.ID, guarded.Epoch, c.ID, c.Epoch); err != nil {
		t.Fatalf("DestroySavedStopped: %v", err)
	}

	destroying := wsOf(t, a, ws.ID)

	if err := a.RefuseRemoval(ctx, ws.ID, destroying.Epoch, workspace.RemovalUnsaved); !errors.Is(err,
		ErrWorkspaceRefused) {
		t.Fatalf("refusing a removal under way answered %v, want a refusal", err)
	}

	// A REMOVAL WITH DISCARD OF ONE UNDER WAY is the one already under way.
	if err := a.RequestRemoval(ctx, ws.ID, "octocat", false); err != nil {
		t.Fatalf("a removal with discard of one under way: %v", err)
	}

	if got := wsOf(t, a, ws.ID); got.Epoch != destroying.Epoch {
		t.Fatalf("a removal with discard of one under way moved the epoch %d to %d", destroying.Epoch, got.Epoch)
	}
}

// A GUARDED REMOVAL OF A WORKSPACE NOT RUNNING IS COULD-NOT-TELL, said apart from a removal
// refused for a request outstanding.
func TestAGuardedRemovalOfAWorkspaceNotRunningCannotBeRead(t *testing.T) {
	ctx := t.Context()

	a, epoch := newWorkspaceAllocator(t)
	keyed(t, a) // a deployment that suspends has a sealing key (#514)
	g := publishedGolden(t, a, epoch)
	starting, _ := createWorkspace(t, a, g, "starting")

	err := a.RequestRemoval(ctx, starting.ID, "octocat", true)
	if !errors.Is(err, ErrRemovalUnread) || !errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("a guarded removal of a workspace still starting answered %v, want ErrRemovalUnread", err)
	}

	asked, _ := runningWorkspace(t, a, g, "asked")
	if err := a.RequestWorkspace(ctx, asked.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatal(err)
	}

	if err := a.RequestRemoval(ctx, asked.ID, "octocat", true); errors.Is(err, ErrRemovalUnread) ||
		!errors.Is(err, ErrWorkspaceRefused) {
		t.Fatalf("a guarded removal over a suspend answered %v, want a refusal that is not could-not-tell", err)
	}
}

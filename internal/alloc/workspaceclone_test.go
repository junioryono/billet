package alloc

import (
	"testing"

	"github.com/junioryono/billet/internal/workspace"
)

// A CREATE'S CLONE IS RECORDED PENDING WITH ITS REF, AND A FORK'S IS NOT ASKED (#1150):
// what became of it is an observation, recorded once over a clone still pending and
// without moving the workspace's epoch, and only an outcome of the closed set is kept.
func TestACreatesCloneIsRecordedPendingAndSettledOnce(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	ws, _, err := a.CreateWorkspace(ctx, CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: "cloned", GoldenID: g.ID, CreatedBy: "test", Ref: "feature/x",
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}

	before := wsOf(t, a, ws.ID)
	if before.Ref != "feature/x" || before.Clone != workspace.ClonePending || before.CloneRefusal != "" {
		t.Fatalf("a create is recorded with ref %q, clone %q, refusal %q; want feature/x, pending, none",
			before.Ref, before.Clone, before.CloneRefusal)
	}

	for name, c := range map[string]struct {
		state workspace.CloneState
		why   workspace.CloneRefusal
	}{
		"pending":                {workspace.ClonePending, ""},
		"cloned with a reason":   {workspace.CloneCloned, workspace.CloneFailed},
		"refused with no reason": {workspace.CloneRefused, ""},
		"refused for git's word": {workspace.CloneRefused, "fatal: Authentication failed"},
		"no state":               {"", ""},
	} {
		if err := a.SetWorkspaceClone(ctx, ws.ID, c.state, c.why); err == nil {
			t.Errorf("%s was recorded", name)
		}
	}

	if err := a.SetWorkspaceClone(ctx, ws.ID, workspace.CloneRefused, workspace.CloneRefNotFound); err != nil {
		t.Fatalf("SetWorkspaceClone: %v", err)
	}

	got := wsOf(t, a, ws.ID)
	if got.Clone != workspace.CloneRefused || got.CloneRefusal != workspace.CloneRefNotFound ||
		got.Epoch != before.Epoch || got.UpdatedAt != before.UpdatedAt {
		t.Errorf("after the refusal the workspace says %q/%q at epoch %d (updated %s); want refused/%s at %d (%s)",
			got.Clone, got.CloneRefusal, got.Epoch, got.UpdatedAt, workspace.CloneRefNotFound, before.Epoch,
			before.UpdatedAt)
	}

	// SETTLED ONCE: a later, staler answer never rewrites an outcome recorded.
	if err := a.SetWorkspaceClone(ctx, ws.ID, workspace.CloneCloned, ""); err != nil {
		t.Fatalf("SetWorkspaceClone over a settled clone: %v", err)
	}

	if got := wsOf(t, a, ws.ID); got.Clone != workspace.CloneRefused {
		t.Errorf("a settled clone was rewritten to %q", got.Clone)
	}

	source, _ := runningWorkspace(t, a, g, "source")

	fork, _, _, err := a.ForkWorkspace(ctx, source.ID, "forked", "", "test", 0, octocatOnTest)
	if err != nil {
		t.Fatalf("ForkWorkspace: %v", err)
	}

	if got := wsOf(t, a, fork.ID); got.Clone != "" || got.Ref != "" {
		t.Errorf("a fork is recorded with clone %q at %q; a fork's checkout is its source's copy", got.Clone, got.Ref)
	}

	if err := a.SetWorkspaceClone(ctx, fork.ID, workspace.CloneCloned, ""); err != nil {
		t.Fatal(err)
	}

	if got := wsOf(t, a, fork.ID); got.Clone != "" {
		t.Errorf("a fork that asked no clone was recorded %q", got.Clone)
	}
}

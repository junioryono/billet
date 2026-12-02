package e2e

import (
	"testing"

	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A CREATE'S CLONE, THROUGH THE WHOLE STACK (#1150): the plane carries its ref over the
// node wire, the node's backend clones it, the controller asks what became of it and
// records it; a refused clone says why and its workspace runs on; and a fork asks none.
func TestACreatesCloneIsCarriedOutAndARefusedOneSaysWhy(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}

	s := newStack(t, workspaceStackOpts(host, gate)...)
	stop := s.run(t)
	defer stop()

	golden := buildGolden(t, s)
	ctl := s.scheduler.Workspaces()

	host.ScriptClone("acme/test", "gone", guestclone.Outcome{State: guestclone.Refused,
		Reason: guestclone.RefNotFound})

	create := func(name, ref string) workspace.Workspace {
		t.Helper()

		ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
			Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: name, GoldenID: golden.ID,
			By: "octocat", Ref: ref,
		})
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}

		return awaitWorkspace(t, s, ws.ID, workspace.StateRunning)
	}

	cloned, refused := create("cloned", "feature/x"), create("refused", "gone")

	for _, ws := range []workspace.Workspace{cloned, refused} {
		waitUntil(t, "workspace "+ws.Name+"'s clone to be settled", func() bool {
			return workspaceIn(t, s, ws.ID).Clone != workspace.ClonePending
		})
	}

	if got := workspaceIn(t, s, cloned.ID); got.Ref != "feature/x" || got.Clone != workspace.CloneCloned {
		t.Errorf("the create at feature/x is recorded %q with its clone %q, want cloned", got.Ref, got.Clone)
	}

	if content, branch, ok := host.VolumeFile(cloned.Volume, ".git/HEAD"); !ok || branch != "feature/x" ||
		content != "ref: feature/x" {
		t.Errorf("the checkout holds HEAD %q on %q (%t), want the clone of feature/x", content, branch, ok)
	}

	got := workspaceIn(t, s, refused.ID)
	if got.Clone != workspace.CloneRefused || got.CloneRefusal != workspace.CloneRefNotFound ||
		got.State != workspace.StateRunning {
		t.Errorf("the create at a ref the repository has not is %s with its clone %q/%q, want running, "+
			"refused ref_not_found", got.State, got.Clone, got.CloneRefusal)
	}

	fork, err := ctl.Fork(t.Context(), cloned.ID, "forked", "", "octocat")
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}

	fork = awaitWorkspace(t, s, fork.ID, workspace.StateRunning)
	if fork.Clone != "" || fork.Ref != "" {
		t.Errorf("a fork is recorded with its clone %q at %q; its checkout is its source's copy", fork.Clone,
			fork.Ref)
	}
}

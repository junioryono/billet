package e2e

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A FORK WHOSE COPY ITS HOST REFUSES FOR GOOD IS DESTROYED, SAYING WHY, AND NEVER ASKED
// AGAIN (#1150): the refusal is recorded as the destroy's request, the fork's compute is
// released on its host's proof, and its source runs on untouched.
func TestAForkWhoseCopyIsRefusedForGoodIsDestroyedSayingWhy(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}

	s := newStack(t, workspaceStackOpts(host, gate)...)
	s.run(t)

	golden := buildGolden(t, s)

	source, err := s.scheduler.Workspaces().Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "source",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	source = awaitWorkspace(t, s, source.ID, workspace.StateRunning)

	// A BRANCH ITS GUEST WOULD REFUSE IS REFUSED WHERE THE FORK IS ASKED FOR, before anything
	// is recorded or charged.
	for _, branch := range []string{"--upload-pack=x", strings.Repeat("a", 40), "HEAD", "refs/heads/x"} {
		if ws, err := s.scheduler.Workspaces().Fork(t.Context(), source.ID, "bad-branch", branch, "octocat"); !errors.Is(err,
			alloc.ErrWorkspaceRefused) {
			t.Errorf("a fork on the branch %q = %+v, %v; want it refused", branch, ws, err)
		}
	}

	host.ScriptForkRefusal("view_unsafe")

	fork, err := s.scheduler.Workspaces().Fork(t.Context(), source.ID, "refused", "", "octocat")
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}

	fork = awaitWorkspace(t, s, fork.ID, workspace.StateDestroyed)

	if !strings.Contains(fork.RequestedBy, "could not be copied") || !strings.Contains(fork.RequestedBy, "view_unsafe") {
		t.Errorf("the refused fork was destroyed on a request by %q, want one saying its copy was refused and why",
			fork.RequestedBy)
	}

	if got := workspaceIn(t, s, source.ID); got.State != workspace.StateRunning ||
		got.CurrentCompute != source.CurrentCompute {
		t.Errorf("a refused fork took its source to %s on %s", got.State, got.CurrentCompute)
	}

	// EVERY VMM IS STARTED WITH ITS OWNER'S GITHUB ID, which a view is stamped with.
	if source.OwnerID <= 0 || host.OwnerIDOf(source.ID) != source.OwnerID {
		t.Errorf("the source's VMM was started with owner %d, want its owner's id %d", host.OwnerIDOf(source.ID),
			source.OwnerID)
	}

	// A VIEW ITS SOURCE'S HOST REFUSES FOR GOOD ends its fork likewise.
	host.ScriptForkRefusal("")
	host.ScriptViewRefusal("source_predates")

	viewless, err := s.scheduler.Workspaces().Fork(t.Context(), source.ID, "viewless", "", "octocat")
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}

	viewless = awaitWorkspace(t, s, viewless.ID, workspace.StateDestroyed)

	if !strings.Contains(viewless.RequestedBy, "could not be viewed") ||
		!strings.Contains(viewless.RequestedBy, "source_predates") {
		t.Errorf("a fork whose view was refused was destroyed on a request by %q, want one saying why",
			viewless.RequestedBy)
	}
}

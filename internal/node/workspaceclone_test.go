package node

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// cloningHost is a launching host that says what became of a workspace's clone.
type cloningHost struct {
	*launchingHost

	outcome provider.CloneOutcome
	err     error
	asked   []string
}

func (h *cloningHost) CloneOutcome(_ context.Context, instance, ws string) (provider.CloneOutcome, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.asked = append(h.asked, instance+" "+ws)

	return h.outcome, h.err
}

func cloningRunner(t *testing.T) (*Runner, *cloningHost) {
	t.Helper()

	host := &cloningHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker,
		live: map[string]*provider.Instance{}}}}
	a, node := newAllocatorWithHost(t)

	return New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil), host
}

// A CREATE'S CLONE REACHES THE BACKEND IN ITS SPEC (#1150), at its owner's ref.
func TestACreatesCloneReachesTheBackend(t *testing.T) {
	t.Parallel()

	r, host := launchingRunner(t, nil)

	cmd := aLaunch()
	cmd.Clone = &nodeapi.WorkspaceClone{Ref: "feature/x"}
	cmd.Repository, cmd.Deliveries = "acme/web", nodeapi.WorkspaceDeliveries{aDelivered()}

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false); !res.OK {
		t.Fatalf("the launch = %+v", res)
	}

	host.mu.Lock()
	defer host.mu.Unlock()

	if len(host.launched) != 1 || host.launched[0].Workspace.Clone == nil ||
		host.launched[0].Workspace.Clone.Ref != "feature/x" {
		t.Fatalf("the backend was launched with %+v, want the clone of feature/x", host.launched)
	}
}

// A CLONE ON ANYTHING BUT A LAUNCH, OR AT A REF THE GUEST REFUSES, IS REFUSED UNASKED: the
// backend is asked nothing, and the plane is told nothing was attempted.
func TestACloneThatIsNotACreatesIsRefusedUnasked(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		kind    nodeapi.CommandKind
		ref     string
		noToken bool
	}{
		"a fork's":                  {kind: nodeapi.CommandWorkspaceFork, ref: "main"},
		"a resume's":                {kind: nodeapi.CommandWorkspaceResume, ref: "main"},
		"a ref git reads as a flag": {kind: nodeapi.CommandWorkspaceLaunch, ref: "--upload-pack=x"},
		"a launch with no token":    {kind: nodeapi.CommandWorkspaceLaunch, ref: "main", noToken: true},
	} {
		r, host := launchingRunner(t, nil)

		cmd := aLaunch()
		cmd.Clone = &nodeapi.WorkspaceClone{Ref: c.ref}

		if !c.noToken {
			cmd.Repository, cmd.Deliveries = "acme/web", nodeapi.WorkspaceDeliveries{aDelivered()}
		}

		want := map[bool]string{false: "clone", true: "no repository token"}[c.noToken]

		// REFUSED FOR ITS CLONE ON A DRAINING NODE TOO, before its look for what is there.
		for _, draining := range []bool{false, true} {
			res := r.WorkspaceCommand(t.Context(), c.kind, cmd, draining)
			if res.OK || !res.Workspace.NotAttempted || !strings.Contains(res.Error, want) {
				t.Errorf("%s (draining %t): %+v, want it refused for its clone, not attempted", name, draining, res)
			}
		}

		host.mu.Lock()
		if len(host.launched) != 0 {
			t.Errorf("%s: the backend was launched", name)
		}
		host.mu.Unlock()
	}
}

// WHAT BECAME OF A CLONE IS THE BACKEND'S ANSWER, CARRIED WHOLE; one it cannot give, or
// that no guest writes, is an error the plane reads as a clone pending.
func TestAClonesOutcomeIsTheBackendsWhole(t *testing.T) {
	t.Parallel()

	r, host := cloningRunner(t)
	cmd := nodeapi.WorkspaceCommand{Compute: aLaunch().Compute, Workspace: aLaunch().Workspace}
	commit := strings.Repeat("ab", 20)

	host.outcome = provider.CloneOutcome{Outcome: guestclone.Outcome{State: guestclone.Cloned, Commit: commit}}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceClone, cmd, false)
	if !res.OK || res.Workspace.Clone == nil ||
		*res.Workspace.Clone != (nodeapi.CloneOutcome{State: "cloned", Commit: commit}) {
		t.Fatalf("a cloned outcome = %+v (%+v)", res, res.Workspace.Clone)
	}

	if want := "billet-" + cmd.Compute + " " + cmd.Workspace; len(host.asked) != 1 || host.asked[0] != want {
		t.Errorf("the backend was asked %v, want %q", host.asked, want)
	}

	host.outcome = provider.CloneOutcome{GoldenPredates: true}
	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceClone, cmd, false); !res.OK ||
		res.Workspace.Clone == nil || !res.Workspace.Clone.GoldenPredates {
		t.Errorf("a golden predating the clone = %+v", res.Workspace.Clone)
	}

	for name, h := range map[string]struct {
		outcome provider.CloneOutcome
		err     error
	}{
		"could not tell":    {err: errors.New("no listener")},
		"no guest's answer": {outcome: provider.CloneOutcome{Outcome: guestclone.Outcome{State: guestclone.Cloned, Commit: "HEAD"}}},
		"the host's word beside the guest's": {outcome: provider.CloneOutcome{NotAsked: true,
			Outcome: guestclone.Outcome{State: guestclone.Pending}}},
		"both of the host's words": {outcome: provider.CloneOutcome{NotAsked: true, GoldenPredates: true}},
	} {
		host.outcome, host.err = h.outcome, h.err

		if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceClone, cmd, false); res.OK ||
			res.Workspace.Clone != nil {
			t.Errorf("%s: %+v, want an error and no outcome", name, res)
		}
	}
}

// A BACKEND THAT CANNOT SAY ANSWERS AN ERROR, never an outcome.
func TestABackendThatCannotSayWhatBecameOfACloneSaysSo(t *testing.T) {
	t.Parallel()

	r, _ := launchingRunner(t, nil)
	cmd := nodeapi.WorkspaceCommand{Compute: aLaunch().Compute, Workspace: aLaunch().Workspace}

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceClone, cmd, false); res.OK ||
		res.Workspace.Clone != nil || !strings.Contains(res.Error, "clone") {
		t.Errorf("a backend with no CloneReporter = %+v", res)
	}
}

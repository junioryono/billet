package app

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// renamedAccess is grantedAccess whose proof names the repository by an id a test sets: a
// repository renamed and its name given to another answers another id.
type renamedAccess struct {
	grantedAccess

	mu                       sync.Mutex
	repository, organisation int64
}

func (r *renamedAccess) ProveNewOwner(context.Context, string, string, string) (alloc.ProvedOwner, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	proved := provedOctocat
	if r.repository != 0 {
		proved.Repository = r.repository
	}

	if r.organisation != 0 {
		proved.Organisation = r.organisation
	}

	return proved, nil
}

func (r *renamedAccess) set(repository, organisation int64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.repository, r.organisation = repository, organisation
}

// conversationController is a controller whose node speaks this build's wire and attaches
// EFS homes, as a deployment that keeps conversations in its owners' homes does, its
// proofs answered by access.
func conversationController(t *testing.T, access *renamedAccess) (*workspacectl.Controller, *alloc.Allocator,
	*scriptedWire,
) {
	t.Helper()

	clock := &tokenClock{t: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)}

	ctl, a, wire, _, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}},
		Homes:   &config.HomesConfig{Backend: config.HomesEFS}},
		workspacectl.WithClock(clock.now), workspacectl.WithHomes(&fakeHomes{clock: clock}),
		workspacectl.WithWriteAccess(access))

	registerAt(t, a, wire, nodeapi.Version)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.Version}
	wire.homes = []string{config.HomesEFS}
	wire.mu.Unlock()

	return ctl, a, wire
}

// registerAt registers the scripted node again in the ledger at version, which placement
// reads, and has the scripted wire answer under that registration.
func registerAt(t *testing.T, a *alloc.Allocator, wire *scriptedWire, version int) {
	t.Helper()

	epoch, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: ctlNode, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
		WireMin: nodeapi.MinVersion, WireMax: version, WireVersion: version, RunsWorkspaces: true, BuildsGoldens: true,
		GoldenStore: ctlStore, SuspendsWorkspaces: true,
	})
	if err != nil {
		t.Fatalf("RegisterNode at %d: %v", version, err)
	}

	wire.mu.Lock()
	wire.epoch = epoch
	wire.mu.Unlock()
}

// lastStart is the workspace command of the newest start of kind the wire was asked.
func lastStart(t *testing.T, wire *scriptedWire, kind nodeapi.CommandKind) nodeapi.WorkspaceCommand {
	t.Helper()

	wire.mu.Lock()
	defer wire.mu.Unlock()

	for i := len(wire.asked) - 1; i >= 0; i-- {
		if wire.asked[i].Kind == kind && wire.asked[i].Workspace != nil {
			return *wire.asked[i].Workspace
		}
	}

	t.Fatalf("no %s was asked", kind)

	return nodeapi.WorkspaceCommand{}
}

// A RESUMED CONVERSATION IS ITS ASKER'S OWN, KEPT IN THEIR HOME, AND RESUMED ONLY IN ITS
// OWN REPOSITORY (#1037): a start that carried its owner's home records that its
// conversation is kept there; a resume looks the conversation up among the asker's own
// workspaces by GitHub's id for them, takes its repository and, unless the asker names
// one, its branch from the newest holder, and is refused for another repository by name
// or by GitHub's id, for an asker named by no id, for a conversation none of theirs
// recorded, while a workspace holds it, and with no branch either way; and the start
// carries the conversation, resumed, beside the workspace's name.
func TestAResumeIsTheAskersOwnConversationInItsOwnRepository(t *testing.T) {
	t.Parallel()

	access := &renamedAccess{}
	ctl, a, wire := conversationController(t, access)
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	golden := first.GoldenID

	passes(t, ctl, 2)

	if got := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch); got.AgentConversation != first.Conversation ||
		got.AgentResume || got.Name != "first" {
		t.Fatalf("the start carried conversation %q (resume %t) beside %q; want %q begun beside first",
			got.AgentConversation, got.AgentResume, got.Name, first.Conversation)
	}

	if row := workspaceRow(t, a, first.ID); row.ConversationHome != config.HomesEFS {
		t.Fatal("a start that carried its owner's home did not record its conversation kept there")
	}

	conversation := first.Conversation

	resume := func(name string, edit func(*workspacectl.CreateRequest)) (workspace.Workspace, error) {
		req := workspacectl.CreateRequest{Owner: "octocat", Name: name, By: "octocat", GoldenID: golden,
			OwnerID: provedOctocat.User, Resume: conversation}
		if edit != nil {
			edit(&req)
		}

		return ctl.Create(ctx, req)
	}

	// HELD WHILE ITS WORKSPACE RUNS, refused before GitHub is asked.
	if _, err := resume("early", func(r *workspacectl.CreateRequest) { r.Ref = "main" }); !errors.Is(err,
		alloc.ErrConversationHeld) {
		t.Fatalf("a resume of a conversation a running workspace holds answered %v", err)
	}

	if err := a.SetCheckoutBranch(ctx, first.ID, "feature/resumed"); err != nil {
		t.Fatal(err)
	}

	removeWorkspace(t, ctl, a, first.ID)

	// EACH REFUSED BY ITS OWN RULE, not by a later check that would refuse it anyway: the
	// golden's repository, the owner's proof, or a lookup that found nothing.
	for name, tc := range map[string]struct {
		edit func(*workspacectl.CreateRequest)
		says string
		is   error
	}{
		"another repository": {edit: func(r *workspacectl.CreateRequest) { r.Repository = "acme/other" },
			says: "resumes only in its own repository"},
		"nobody's by id": {edit: func(r *workspacectl.CreateRequest) { r.OwnerID = 0 },
			says: "names nobody by GitHub's id"},
		"another person's": {edit: func(r *workspacectl.CreateRequest) { r.OwnerID = provedOctocat.User + 1 },
			is: workspacectl.ErrConversationUnknown},
		"never recorded, named whole": {edit: func(r *workspacectl.CreateRequest) {
			r.Resume, r.Repository, r.Ref = "0f8a3a3e-5c1d-4b7e-9a51-2e6b0c4d9f10", "acme/web", "main"
		}, is: workspacectl.ErrConversationUnknown},
		"not a conversation": {edit: func(r *workspacectl.CreateRequest) { r.Resume = "0F8A3A3E-5C1D-4B7E-9A51-2E6B0C4D9F10" },
			says: "UUID in lower case"},
	} {
		_, err := resume("refused", tc.edit)

		switch {
		case !errors.Is(err, alloc.ErrWorkspaceRefused):
			t.Errorf("a resume of %s answered %v, want ErrWorkspaceRefused", name, err)
		case tc.says != "" && !strings.Contains(err.Error(), tc.says):
			t.Errorf("a resume of %s was refused %v, not by its own rule (%q)", name, err, tc.says)
		case tc.is != nil && !errors.Is(err, tc.is):
			t.Errorf("a resume of %s was refused %v, want %v", name, err, tc.is)
		}
	}

	// A REPOSITORY RENAMED AND ITS NAME GIVEN TO ANOTHER is not the conversation's.
	for name, ids := range map[string][2]int64{
		"its repository": {provedOctocat.Repository + 1, 0}, "its organisation": {0, provedOctocat.Organisation + 1},
	} {
		access.set(ids[0], ids[1])

		if _, err := resume("renamed", nil); err == nil || !strings.Contains(err.Error(), "by GitHub's ids") {
			t.Errorf("a resume whose GitHub proof names %s by another id answered %v", name, err)
		}
	}

	access.set(0, 0)

	if open, err := a.OpenWorkspaces(ctx); err != nil || len(open) != 0 {
		t.Fatalf("refused resumes recorded %d workspaces (%v)", len(open), err)
	}

	resumed, err := resume("resumed", nil)
	if err != nil {
		t.Fatalf("a resume naming neither repository nor ref: %v", err)
	}

	if resumed.Repository != "acme/web" || resumed.Ref != "feature/resumed" || resumed.Conversation != conversation ||
		!resumed.ConversationResumed {
		t.Fatalf("the resume recorded %s at %q on %q (resumed %t)", resumed.Repository, resumed.Ref,
			resumed.Conversation, resumed.ConversationResumed)
	}

	passes(t, ctl, 2)

	if got := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch); got.AgentConversation != conversation ||
		!got.AgentResume || got.Name != "resumed" {
		t.Fatalf("the resume's start carried %q (resume %t) beside %q; want %q resumed", got.AgentConversation,
			got.AgentResume, got.Name, conversation)
	}

	// NO BRANCH CLAIMED, AND NONE NAMED: refused, naming --ref's need; named, it goes ahead.
	removeWorkspace(t, ctl, a, resumed.ID)

	if _, err := resume("unbranched", nil); !errors.Is(err, workspacectl.ErrResumeNeedsRef) {
		t.Fatalf("a resume whose workspace claimed no branch, naming none, answered %v", err)
	}

	if _, err := resume("named", func(r *workspacectl.CreateRequest) { r.Ref = "main" }); err != nil {
		t.Fatalf("a resume naming its ref: %v", err)
	}
}

// A CONVERSATION KEPT ON ITS WORKSPACE'S OWN DISK ENDED WITH IT (#1037): a workspace whose
// start carried no home, as in a deployment keeping none, records none kept, and a
// resume of its conversation is refused saying so, whatever the asker names.
func TestAConversationNeverKeptInAHomeIsNotResumed(t *testing.T) {
	t.Parallel()

	ctl, a, _, _ := cloneController(t)
	golden := publishedGoldenFor(t, ctl, a)
	ctx := t.Context()

	first, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "homeless", By: "octocat", GoldenID: golden, OwnerID: provedOctocat.User})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 2)

	if row := workspaceRow(t, a, first.ID); row.ConversationHome != "" {
		t.Fatal("a start that carried no home recorded its conversation kept in one")
	}

	removeWorkspace(t, ctl, a, first.ID)

	if _, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: "resumed", By: "octocat",
		GoldenID: golden, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"}); !errors.Is(err,
		workspacectl.ErrConversationNotKept) {
		t.Fatalf("a resume of a conversation never kept in a home answered %v", err)
	}
}

// ANOTHER BACKEND'S HOME IS ANOTHER HOME (#1037): a conversation kept in a CephFS home is
// refused a resume once the deployment's homes are EFS, saying where it was kept.
func TestAConversationKeptInAnotherBackendsHomeIsNotResumed(t *testing.T) {
	t.Parallel()

	ctl, a, _ := conversationController(t, &renamedAccess{})
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "cephfs-kept")
	if err := a.SetConversationHome(ctx, first.ID, config.HomesCephFS); err != nil {
		t.Fatal(err)
	}

	removeWorkspace(t, ctl, a, first.ID)

	if got := workspaceRow(t, a, first.ID); got.ConversationHome != config.HomesCephFS {
		t.Fatalf("the workspace's conversation home moved to %q; a proof is never moved", got.ConversationHome)
	}

	_, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: "resumed", By: "octocat",
		GoldenID: first.GoldenID, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"})
	if !errors.Is(err, workspacectl.ErrConversationNotKept) || !strings.Contains(err.Error(), "kept in a cephfs home") {
		t.Fatalf("a resume of a conversation kept in another backend's home answered %v", err)
	}
}

// A RESUMED CONVERSATION IS NEVER SENT TO A PROCESS THAT CANNOT BE TOLD (#1037): placement
// takes it only to a node at VersionHomes; one whose process there is now older (a node
// rolled back after it registered) is ended before anything is fetched or minted for it,
// saying why, while it was handed to no host; and a new conversation goes to such a
// process as before, without the fields it does not read.
func TestAResumeIsNeverSentWhereItsAgentCannotBeTold(t *testing.T) {
	t.Parallel()

	ctl, a, wire := conversationController(t, &renamedAccess{})
	ctx := t.Context()

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)
	removeWorkspace(t, ctl, a, first.ID)

	resumeReq := func(name string) workspacectl.CreateRequest {
		return workspacectl.CreateRequest{Owner: "octocat", Name: name, By: "octocat", GoldenID: first.GoldenID,
			OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"}
	}

	// PLACED ONLY ON A NODE THAT CAN BE TOLD: the ledger's node below VersionHomes takes none.
	registerAt(t, a, wire, nodeapi.VersionHomes-1)
	passes(t, ctl, 2)

	if _, err := ctl.Create(ctx, resumeReq("unplaced")); !errors.Is(err, alloc.ErrNoCapacity) {
		t.Fatalf("a resume with only a node below VersionHomes answered %v, want no capacity", err)
	}

	// PLACED, THEN ITS PROCESS IS OLDER: ended, nothing sent or made.
	registerAt(t, a, wire, nodeapi.Version)
	passes(t, ctl, 2)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomes - 1}
	wire.mu.Unlock()

	before := wire.count(nodeapi.CommandWorkspaceLaunch)

	resumed, err := ctl.Create(ctx, resumeReq("resumed"))
	if err != nil {
		t.Fatalf("Create resuming: %v", err)
	}

	passes(t, ctl, 2)

	if got := wire.count(nodeapi.CommandWorkspaceLaunch); got != before {
		t.Fatalf("a resume was sent to a process older than VersionHomes (%d launches, %d before)", got, before)
	}

	cmp, err := a.WorkspaceCompute(ctx, resumed.CurrentCompute)
	if err != nil {
		t.Fatal(err)
	}

	if cmp.Phase != workspace.PhaseRefused || !strings.Contains(cmp.Detail, "could not be told to resume it") {
		t.Fatalf("the resume's compute is %s (%q), want refused for its host's wire", cmp.Phase, cmp.Detail)
	}

	for range 6 {
		if workspaceRow(t, a, resumed.ID).State.Terminal() {
			break
		}

		passes(t, ctl, 1)
	}

	// TAKEN BY A PROCESS THAT COULD BE TOLD, ITS ANSWER LOST, AND THAT PROCESS REPLACED BY AN
	// OLDER ONE: held, never stopped through a process that cannot let go of the home the
	// start was given.
	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.Version}
	wire.loseLaunch = true
	wire.mu.Unlock()

	taken, err := ctl.Create(ctx, resumeReq("taken"))
	if err != nil {
		t.Fatalf("Create resuming again: %v", err)
	}

	passes(t, ctl, 1)

	if got, err := a.WorkspaceCompute(ctx, taken.CurrentCompute); err != nil || got.Phase != workspace.PhaseLaunching {
		t.Fatalf("the taken start's compute is %s (%v), want launching", got.Phase, err)
	}

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomes - 1}
	wire.mu.Unlock()

	stops := wire.count(nodeapi.CommandWorkspaceDestroy)

	passes(t, ctl, 2)

	if got := wire.count(nodeapi.CommandWorkspaceDestroy); got != stops {
		t.Fatalf("a taken start was stopped through a process older than VersionHomes (%d destroys)", got-stops)
	}

	if got, err := a.WorkspaceCompute(ctx, taken.CurrentCompute); err != nil || got.Phase != workspace.PhaseLaunching {
		t.Fatalf("the taken start's compute is %s (%v), want it held launching", got.Phase, err)
	}
}

// removeWorkspace removes a workspace with discard and runs the controller until it is
// destroyed, its compute proved gone, as a person's removal is carried out.
func removeWorkspace(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator, id string) {
	t.Helper()

	if err := a.RequestRemoval(t.Context(), id, "octocat", false); err != nil {
		t.Fatalf("RequestRemoval %s: %v", id, err)
	}

	for range 6 {
		if workspaceRow(t, a, id).State == workspace.StateDestroyed {
			return
		}

		passes(t, ctl, 1)
	}

	t.Fatalf("workspace %s is %s after its removal, want destroyed", id, workspaceRow(t, a, id).State)
}

func workspaceRow(t *testing.T, a *alloc.Allocator, id string) workspace.Workspace {
	t.Helper()

	ws, err := a.Workspace(t.Context(), id)
	if err != nil {
		t.Fatalf("Workspace %s: %v", id, err)
	}

	return ws
}

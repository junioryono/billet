package app

import (
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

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

// A RESUMED CONVERSATION IS LOOKED UP AMONG ITS ASKER'S OWN WORKSPACES, BY GITHUB'S ID
// FOR THEM, AND RESUMED ONLY IN ITS OWN REPOSITORY (#1037): its repository and, unless the
// asker names one, its branch are the newest holder's; a mismatched repository, no branch
// either way, or an asker named by no id is refused before anything is recorded; and the
// start carries the conversation, resumed, beside the workspace's name.
func TestAResumeIsTheAskersOwnConversationInItsOwnRepository(t *testing.T) {
	t.Parallel()

	ctl, a, wire, _ := cloneController(t)
	golden := publishedGoldenFor(t, ctl, a)
	ctx := t.Context()

	request := func(name string) workspacectl.CreateRequest {
		return workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: name,
			By: "octocat", GoldenID: golden, OwnerID: provedOctocat.User}
	}

	first, err := ctl.Create(ctx, request("first"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 2)

	if got := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch); got.AgentConversation != first.Conversation ||
		got.AgentResume || got.Name != "first" {
		t.Fatalf("the start carried conversation %q (resume %t) beside %q; want %q begun beside first",
			got.AgentConversation, got.AgentResume, got.Name, first.Conversation)
	}

	conversation := first.Conversation
	if err := a.SetCheckoutBranch(ctx, first.ID, "feature/resumed"); err != nil {
		t.Fatal(err)
	}

	removeWorkspace(t, ctl, a, first.ID)

	resume := func(name string, edit func(*workspacectl.CreateRequest)) (workspace.Workspace, error) {
		req := workspacectl.CreateRequest{Owner: "octocat", Name: name, By: "octocat", GoldenID: golden,
			OwnerID: provedOctocat.User, Resume: conversation}
		if edit != nil {
			edit(&req)
		}

		return ctl.Create(ctx, req)
	}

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
		"not a conversation": {edit: func(r *workspacectl.CreateRequest) { r.Resume = strings.ToUpper(conversation) },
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

// A RESUMED CONVERSATION IS NEVER SENT TO A PROCESS THAT CANNOT BE TOLD (#1037): one older
// than VersionHomes would start its agent on a conversation of its own, the end of the one
// resumed, so the start is ended, saying why, and nothing is sent; a new conversation goes
// to it as before, without the fields it does not read.
func TestAResumeIsNeverSentWhereItsAgentCannotBeTold(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, _ := cloneControllerWithAccess(t)
	golden := publishedGoldenFor(t, ctl, a)
	ctx := t.Context()

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomes - 1}
	wire.mu.Unlock()

	first, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "older", By: "octocat", GoldenID: golden, OwnerID: provedOctocat.User})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 2)

	if got := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch); got.AgentConversation != "" || got.Name != "" {
		t.Fatalf("a process older than VersionHomes was sent conversation %q beside %q", got.AgentConversation,
			got.Name)
	}

	removeWorkspace(t, ctl, a, first.ID)

	before := wire.count(nodeapi.CommandWorkspaceLaunch)
	_, mintedBefore, _ := access.counts()

	resumed, err := ctl.Create(ctx, workspacectl.CreateRequest{Owner: "octocat", Name: "resumed", By: "octocat",
		GoldenID: golden, OwnerID: provedOctocat.User, Resume: first.Conversation, Ref: "main"})
	if err != nil {
		t.Fatalf("Create resuming: %v", err)
	}

	passes(t, ctl, 2)

	if got := wire.count(nodeapi.CommandWorkspaceLaunch); got != before {
		t.Fatalf("a resume was sent to a process older than VersionHomes (%d launches, %d before)", got, before)
	}

	// ENDED BEFORE ANYTHING WAS MADE FOR IT: no token minted, and the reason recorded.
	if _, minted, _ := access.counts(); minted != mintedBefore {
		t.Fatalf("a resume ended for its host's wire minted %d tokens", minted-mintedBefore)
	}

	cmp, err := a.WorkspaceCompute(ctx, resumed.CurrentCompute)
	if err != nil {
		t.Fatal(err)
	}

	if cmp.Phase != workspace.PhaseRefused || !strings.Contains(cmp.Detail, "could not be told to resume it") {
		t.Fatalf("the resume's compute is %s (%q), want refused for its host's wire", cmp.Phase, cmp.Detail)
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

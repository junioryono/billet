package e2e

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/workspace"
)

// A CONVERSATION IS RESUMED IN A NEW WORKSPACE ONCE ITS OWN IS REMOVED (#1037), through
// the real edge, wire, node and controller, from the CLI and from MCP:
//   - a workspace's agent is started on a conversation of billet's choosing, begun;
//   - its removal records the branch its guest said the checkout was on;
//   - a create that resumes it is refused while the workspace holding it runs;
//   - once that workspace is removed, a create by MCP resumes it, in its repository, on
//     that branch, the agent told to resume it;
//   - a create by the CLI resumes it after that one is removed with discard, its guest
//     unread, so no branch was claimed, on the ref the person names.
func TestAConversationIsResumedInANewWorkspaceOnceItsOwnIsRemoved(t *testing.T) {
	o := newOwnerStack(t)
	stop := o.run(t)
	defer stop()

	buildGolden(t, o.stack)

	b, session, env := o.signedInCLI(t)
	mcp := o.mcpSession(t, o.mcpToken(t, b, session))

	decode := func(printed string) api.WorkspaceResponse {
		t.Helper()

		var ws api.WorkspaceResponse
		if err := json.Unmarshal([]byte(printed), &ws); err != nil {
			t.Fatalf("ws printed %s", printed)
		}

		return ws
	}

	agentOf := func(id string) (string, bool) {
		t.Helper()

		conversation, resume, found := o.host.AgentStart(id)
		if !found {
			t.Fatalf("workspace %s runs no VMM", id)
		}

		return conversation, resume
	}

	// BEGUN ON A CONVERSATION OF BILLET'S CHOOSING.
	printed, err := wsRun(t, env, "new", "--repository", "acme/test", "--name", "first", "--wait", "--timeout", "2m",
		"--json")
	if err != nil {
		t.Fatalf("ws new: %v\n%s", err, printed)
	}

	first := decode(printed)
	if workspace.CheckConversation(first.Conversation) != nil || first.ConversationResumed {
		t.Fatalf("a new workspace is recorded on conversation %q (resumed %t), want a new one of billet's",
			first.Conversation, first.ConversationResumed)
	}

	conversation := first.Conversation
	if got, resume := agentOf(first.ID); got != conversation || resume {
		t.Fatalf("its agent was started on %q (resume %t), want %q begun", got, resume, conversation)
	}

	// KEPT IN ITS OWNER'S HOME, as a start carrying a home records it: the simulated host
	// attaches none, so the test says what its start would have proved (the controller's
	// own tests and the real run prove the record).
	if first.ConversationInHome {
		t.Fatalf("a workspace started with no home says its conversation is kept in one")
	}

	if err := o.alloc.SetConversationHome(t.Context(), first.ID); err != nil {
		t.Fatal(err)
	}

	// REFUSED WHILE THE WORKSPACE HOLDING IT RUNS: two agents on one conversation.
	if printed, err := wsRun(t, env, "new", "--resume", conversation, "--name", "early", "--ref", "main"); err == nil ||
		!strings.Contains(err.Error(), "remove it first") {
		t.Fatalf("ws new --resume of a conversation a running workspace holds: %v\n%s", err, printed)
	}

	// ITS REMOVAL RECORDS THE BRANCH ITS GUEST CLAIMS.
	g := &guestCheckout{}
	g.set(guestcheckout.Report{State: guestcheckout.Saved, Branch: "feature/resumed"})
	o.serveCheckout(t, first.ID, g)

	if printed, err := wsRun(t, env, "rm", first.ID, "--wait", "--timeout", "2m"); err != nil {
		t.Fatalf("ws rm: %v\n%s", err, printed)
	}

	if row := workspaceIn(t, o.stack, first.ID); row.State != workspace.StateDestroyed ||
		row.CheckoutBranch != "feature/resumed" {
		t.Fatalf("the removed workspace is %s with its branch %q, want destroyed on feature/resumed", row.State,
			row.CheckoutBranch)
	}

	// RESUMED BY MCP, in its own repository, on that branch, naming neither.
	var second api.WorkspaceResponse
	structuredInto(t, callTool(t, mcp, "create_workspace", map[string]any{"name": "second", "resume": conversation}),
		&second)

	if second.Repository != "acme/test" || second.Ref != "feature/resumed" || second.Conversation != conversation ||
		!second.ConversationResumed {
		t.Fatalf("MCP's resume recorded %s at %q on %q (resumed %t)", second.Repository, second.Ref,
			second.Conversation, second.ConversationResumed)
	}

	awaitWorkspace(t, o.stack, second.ID, workspace.StateRunning)

	if err := o.alloc.SetConversationHome(t.Context(), second.ID); err != nil {
		t.Fatal(err)
	}

	if got, resume := agentOf(second.ID); got != conversation || !resume {
		t.Fatalf("the resumed workspace's agent was started on %q (resume %t), want %q resumed", got, resume,
			conversation)
	}

	// REMOVED WITH DISCARD, its guest serving no checkout: no branch claimed, so a resume
	// that names no ref is refused, and one that names it goes ahead.
	if printed, err := wsRun(t, env, "rm", second.ID, "--discard", "--wait", "--timeout", "2m"); err != nil {
		t.Fatalf("ws rm --discard: %v\n%s", err, printed)
	}

	if printed, err := wsRun(t, env, "new", "--resume", conversation, "--name", "third"); err == nil ||
		!strings.Contains(err.Error(), "name the branch to resume it on") {
		t.Fatalf("ws new --resume with no branch claimed and none named: %v\n%s", err, printed)
	}

	printed, err = wsRun(t, env, "new", "--resume", conversation, "--name", "third", "--ref", "feature/resumed",
		"--wait", "--timeout", "2m", "--json")
	if err != nil {
		t.Fatalf("ws new --resume --ref: %v\n%s", err, printed)
	}

	third := decode(printed)
	if third.Repository != "acme/test" || third.Ref != "feature/resumed" || !third.ConversationResumed {
		t.Fatalf("the CLI's resume recorded %s at %q (resumed %t)", third.Repository, third.Ref,
			third.ConversationResumed)
	}

	if got, resume := agentOf(third.ID); got != conversation || !resume {
		t.Fatalf("the CLI's resumed workspace's agent was started on %q (resume %t), want %q resumed", got, resume,
			conversation)
	}
}

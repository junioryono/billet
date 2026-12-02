package e2e

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/workspace"
)

// A CONVERSATION'S RESUME, THROUGH THE WHOLE STACK (#1037), through the real edge, wire,
// node and controller, from the CLI and from MCP:
//   - a workspace's agent is started on a conversation of billet's choosing, begun;
//   - a create that resumes it is refused while the workspace holding it runs;
//   - its removal records the branch its guest said the checkout was on;
//   - once it is removed, a resume is refused by MCP and by the CLI alike, saying why: this
//     stack's workspaces are given no home, so nothing proved the conversation kept in one,
//     and one proved kept in a home of a backend the deployment no longer gives is refused
//     too. The resume that goes ahead, with a home, is the controller's tests' and the real
//     run's, since the simulated host attaches no home.
func TestAConversationIsResumedOnlyFromItsOwnersHome(t *testing.T) {
	o := newOwnerStack(t)
	stop := o.run(t)
	defer stop()

	buildGolden(t, o.stack)

	b, session, env := o.signedInCLI(t)
	mcp := o.mcpSession(t, o.mcpToken(t, b, session))

	printed, err := wsRun(t, env, "new", "--repository", "acme/test", "--name", "first", "--wait", "--timeout", "2m",
		"--json")
	if err != nil {
		t.Fatalf("ws new: %v\n%s", err, printed)
	}

	var first api.WorkspaceResponse
	if err := json.Unmarshal([]byte(printed), &first); err != nil {
		t.Fatalf("ws new printed %s", printed)
	}

	// BEGUN ON A CONVERSATION OF BILLET'S CHOOSING, never proved kept in a home.
	if workspace.CheckConversation(first.Conversation) != nil || first.ConversationResumed || first.ConversationInHome {
		t.Fatalf("a new workspace is recorded on conversation %q (resumed %t, in a home %t), want a new one of "+
			"billet's, begun, kept in no home", first.Conversation, first.ConversationResumed, first.ConversationInHome)
	}

	conversation := first.Conversation
	if got, resume, found := o.host.AgentStart(first.ID); !found || got != conversation || resume {
		t.Fatalf("its agent was started on %q (resume %t, running %t), want %q begun", got, resume, found,
			conversation)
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

	// NEVER PROVED KEPT IN A HOME: refused by MCP, naming neither repository nor ref.
	if res := callTool(t, mcp, "create_workspace", map[string]any{"name": "second", "resume": conversation}); !res.IsError ||
		!strings.Contains(toolText(res), "never proved kept in your home") {
		t.Fatalf("MCP's resume of a conversation kept in no home: %+v", res)
	}

	// KEPT IN A HOME OF A BACKEND THIS DEPLOYMENT DOES NOT GIVE: refused by the CLI, saying so.
	if err := o.alloc.SetConversationHome(t.Context(), first.ID, config.HomesCephFS); err != nil {
		t.Fatal(err)
	}

	if printed, err := wsRun(t, env, "new", "--resume", conversation, "--name", "third"); err == nil ||
		!strings.Contains(err.Error(), "this deployment gives workspaces none") {
		t.Fatalf("ws new --resume of a conversation kept in a home no more given: %v\n%s", err, printed)
	}

	if open, err := o.alloc.OpenWorkspaces(t.Context()); err != nil || len(open) != 0 {
		t.Fatalf("refused resumes recorded %d workspaces (%v)", len(open), err)
	}
}

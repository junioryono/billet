package e2e

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/schedule"
)

// A SCHEDULED RUN, THROUGH THE WHOLE STACK (#1321), through the real edge, wire, node and
// controllers, from the CLI:
//   - a schedule is recorded for its owner, its rule read back as the editor reads it;
//   - fired now where the owner never proved a home signed in, the run is refused, saying so,
//     and nothing starts;
//   - fired where one of the owner's workspaces proved its home mounted, the controller proves
//     the owner again, creates the run's workspace, and its launch carries the prompt and the
//     permission mode to the host, which begins the agent's conversation on them.
//
// The agent's end, the pull request and the run's workspace's removal are the controller's
// tests' and the real run's: the simulated host runs no agent to finish.
func TestAScheduledRunOpensAWorkspaceAskedItsPrompt(t *testing.T) {
	o := newOwnerStack(t)
	stop := o.run(t)
	defer stop()

	buildGolden(t, o.stack)

	_, _, env := o.signedInCLI(t)

	printed, err := wsRun(t, env, "schedule", "new", "--name", "nightly", "--repository", "acme/test", "--unit",
		"day", "--on", "all", "--at", "3:00AM", "--prompt", "Fix the flaky test.", "--permission-mode", "acceptEdits",
		"--time-limit", "30m", "--json")
	if err != nil {
		t.Fatalf("ws schedule new: %v\n%s", err, printed)
	}

	var s apiwire.ScheduleResponse
	if err := json.Unmarshal([]byte(printed), &s); err != nil || s.Description != "Every 1 day on Monday to Sunday at 3:00 AM" ||
		s.NextRunAt == "" || s.PermissionMode != "acceptEdits" {
		t.Fatalf("ws schedule new printed %s (%v)", printed, err)
	}

	// NEVER SIGNED IN FROM A WORKSPACE: refused, saying so, and no workspace is made.
	printed, err = wsRun(t, env, "schedule", "run", "nightly", "--json")
	if err != nil {
		t.Fatalf("ws schedule run: %v\n%s", err, printed)
	}

	var refused apiwire.RunResponse
	if err := json.Unmarshal([]byte(printed), &refused); err != nil || refused.Outcome != "refused" ||
		refused.Reason != string(schedule.ReasonNoHome) || refused.WorkspaceID != "" {
		t.Fatalf("a run before any home was proved printed %s (%v), want refused for no_home", printed, err)
	}

	// ONE OF THE OWNER'S WORKSPACES PROVED ITS HOME MOUNTED: this stack gives no home, so its
	// proof is recorded on the ledger as a node's start records it, and the run fired as the
	// controller fires one where homes are given.
	printed, err = wsRun(t, env, "new", "--repository", "acme/test", "--name", "signed-in", "--wait", "--timeout",
		"2m", "--json")
	if err != nil {
		t.Fatalf("ws new: %v\n%s", err, printed)
	}

	var signedIn apiwire.WorkspaceResponse
	if err := json.Unmarshal([]byte(printed), &signedIn); err != nil {
		t.Fatalf("ws new printed %s", printed)
	}

	if err := o.alloc.SetConversationHome(t.Context(), signedIn.ID, "cephfs"); err != nil {
		t.Fatal(err)
	}

	run, err := o.alloc.RunNow(t.Context(), s.ID, alloc.Firing{Grace: 15 * time.Minute, Homes: true,
		Quotas: schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24}})
	if err != nil || run.State != schedule.RunFiring {
		t.Fatalf("firing with a proved home: %+v, %v", run, err)
	}

	// THE CONTROLLER PROVES THE OWNER, CREATES THE RUN'S WORKSPACE, AND ITS LAUNCH ASKS THE PROMPT.
	var started schedule.Run

	waitUntil(t, "the run's workspace's agent to be asked its prompt", func() bool {
		got, err := o.alloc.ScheduleRun(t.Context(), run.ID)
		if err != nil || got.WorkspaceID == "" {
			return false
		}

		started = got

		prompt, mode, found := o.host.AgentTask(got.WorkspaceID)

		return found && prompt == "Fix the flaky test." && mode == "acceptEdits"
	})

	conversation, resume, found := o.host.AgentStart(started.WorkspaceID)
	if !found || resume || conversation != started.Conversation || started.Conversation == "" {
		t.Errorf("the run's agent began %q (resume %t, running %t), want the run's own conversation %q begun",
			conversation, resume, found, started.Conversation)
	}

	printed, err = wsRun(t, env, "schedule", "runs", "nightly", "--json")
	if err != nil {
		t.Fatalf("ws schedule runs: %v\n%s", err, printed)
	}

	var runs apiwire.RunList
	if err := json.Unmarshal([]byte(printed), &runs); err != nil || len(runs.Runs) != 2 {
		t.Fatalf("ws schedule runs printed %s (%v), want the refused run and the started one", printed, err)
	}

	for _, r := range runs.Runs {
		if r.ID == run.ID && (r.WorkspaceName != started.WorkspaceName || r.SessionTitle != started.WorkspaceName ||
			r.SessionURL != "https://claude.ai/code") {
			t.Errorf("the started run reads %+v, want its workspace and its session's title", r)
		}
	}
}

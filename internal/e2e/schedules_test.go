package e2e

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/workspace"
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

	// A SCHEDULE IN THE AGENT'S DEFAULT MODE SENDS NO MODE AT ALL: the agent names none.
	printed, err = wsRun(t, env, "schedule", "new", "--name", "plain", "--repository", "acme/test", "--unit",
		"day", "--on", "all", "--at", "3:00AM", "--prompt", "Say hello.", "--permission-mode", "default", "--json")
	if err != nil {
		t.Fatalf("ws schedule new: %v\n%s", err, printed)
	}

	var plain apiwire.ScheduleResponse
	if err := json.Unmarshal([]byte(printed), &plain); err != nil || plain.PermissionMode != "default" {
		t.Fatalf("ws schedule new printed %s (%v)", printed, err)
	}

	second, err := o.alloc.RunNow(t.Context(), plain.ID, alloc.Firing{Grace: 15 * time.Minute, Homes: true,
		Quotas: schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24}})
	if err != nil || second.State != schedule.RunFiring {
		t.Fatalf("firing the default-mode schedule: %+v, %v", second, err)
	}

	waitUntil(t, "the default-mode run's agent to be asked its prompt in no mode", func() bool {
		got, err := o.alloc.ScheduleRun(t.Context(), second.ID)
		if err != nil || got.WorkspaceID == "" {
			return false
		}

		prompt, mode, found := o.host.AgentTask(got.WorkspaceID)

		return found && prompt == "Say hello." && mode == ""
	})
}

// refusedTokens proves an owner as grantedWriteAccess does, and GitHub then refuses every
// repository token: an owner whose access went between a run's proof and its start.
type refusedTokens struct{ grantedWriteAccess }

func (refusedTokens) Mint(context.Context, workspace.Workspace) (github.RepositoryToken, error) {
	return github.RepositoryToken{}, github.ErrNoWriteAccess
}

// A SCHEDULED RUN WHOSE OWNER GITHUB REFUSES A TOKEN AT ITS START ASKS ITS AGENT NOTHING
// (#1321): its start is ended, saying why, rather than ask its prompt beside a checkout that
// holds nothing, and its run fails with its workspace.
func TestAScheduledRunRefusedItsTokenAsksItsAgentNothing(t *testing.T) {
	o := newOwnerStack(t, withWriteAccess(refusedTokens{}))
	stop := o.run(t)
	defer stop()

	g := buildGolden(t, o.stack)

	_, _, env := o.signedInCLI(t)

	printed, err := wsRun(t, env, "schedule", "new", "--name", "nightly", "--repository", "acme/test", "--unit",
		"day", "--on", "all", "--at", "3:00AM", "--prompt", "Fix the flaky test.", "--permission-mode",
		"acceptEdits", "--json")
	if err != nil {
		t.Fatalf("ws schedule new: %v\n%s", err, printed)
	}

	var s apiwire.ScheduleResponse
	if err := json.Unmarshal([]byte(printed), &s); err != nil {
		t.Fatalf("ws schedule new printed %s (%v)", printed, err)
	}

	signedIn, _, err := o.alloc.CreateWorkspace(t.Context(), alloc.CreateRequest{Owner: "octocat",
		Organisation: "acme", OwnerID: 1001, OrganisationID: 9919, Repository: "acme/test", RepositoryID: 7777,
		Name: "signed-in", GoldenID: g.ID, CreatedBy: "test"})
	if err != nil {
		t.Fatal(err)
	}

	if err := o.alloc.SetConversationHome(t.Context(), signedIn.ID, "cephfs"); err != nil {
		t.Fatal(err)
	}

	run, err := o.alloc.RunNow(t.Context(), s.ID, alloc.Firing{Grace: 15 * time.Minute, Homes: true,
		Quotas: schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24}})
	if err != nil || run.State != schedule.RunFiring {
		t.Fatalf("firing: %+v, %v", run, err)
	}

	var ended schedule.Run

	waitUntil(t, "the run refused its token to fail with its workspace", func() bool {
		got, err := o.alloc.ScheduleRun(t.Context(), run.ID)
		ended = got

		return err == nil && got.State == schedule.RunEnded
	})

	if ended.Outcome != schedule.OutcomeFailed || ended.Reason != schedule.ReasonWorkspaceFailed ||
		ended.WorkspaceID == "" {
		t.Errorf("the run ended %+v, want failed with its workspace", ended)
	}

	if prompt, _, found := o.host.AgentTask(ended.WorkspaceID); found || prompt != "" {
		t.Errorf("a run refused its token asked its agent %q, want nothing", prompt)
	}
}

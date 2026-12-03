package node

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
)

const taskConversation = "550e8400-e29b-41d4-a716-446655440000"

// A SCHEDULED RUN'S LAUNCH CARRIES ITS TASK TO THE BACKEND (#1321): the prompt and the mode
// reach the provider's spec as the command named them.
func TestALaunchCarriesItsAgentsTaskToTheBackend(t *testing.T) {
	t.Parallel()

	r, host := homesRunner(t, nil, &recordingHomes{})

	cmd := aLaunch()
	cmd.Name, cmd.AgentConversation = "nightly-20261207-0900", taskConversation
	cmd.AgentPrompt, cmd.AgentPermissionMode = "Fix the flaky test.\n\tThen open a PR.", nodeapi.AgentBypass

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false); !res.OK {
		t.Fatalf("a launch with a task answered %+v", res)
	}

	specs := host.specs()
	if len(specs) != 1 || specs[0].Workspace.AgentPrompt != cmd.AgentPrompt ||
		specs[0].Workspace.AgentPermissionMode != nodeapi.AgentBypass {
		t.Fatalf("the backend was asked %+v, want the launch's prompt and mode", specs)
	}
}

// A TASK ANYWHERE BUT ON A LAUNCH THAT BEGINS ITS CONVERSATION IS REFUSED BEFORE THE BACKEND IS
// ASKED ANYTHING: a fork's or a resume's agent was asked nothing.
func TestATaskOnlyOnALaunchThatBeginsItsConversation(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		kind   nodeapi.CommandKind
		change func(*nodeapi.WorkspaceCommand)
		want   string
	}{
		"on a fork": {nodeapi.CommandWorkspaceFork, func(c *nodeapi.WorkspaceCommand) {
			c.Name, c.AgentConversation, c.AgentPrompt = "w", taskConversation, "do it"
		}, "only a workspace's launch"},
		"with no conversation": {nodeapi.CommandWorkspaceLaunch, func(c *nodeapi.WorkspaceCommand) {
			c.Name, c.AgentPrompt = "w", "do it"
		}, "begins a conversation"},
		"on a resumed conversation": {nodeapi.CommandWorkspaceLaunch, func(c *nodeapi.WorkspaceCommand) {
			c.Name, c.AgentConversation, c.AgentResume, c.AgentPrompt = "w", taskConversation, true, "do it"
		}, "begins a conversation"},
		"a mode outside the set": {nodeapi.CommandWorkspaceLaunch, func(c *nodeapi.WorkspaceCommand) {
			c.Name, c.AgentConversation, c.AgentPrompt, c.AgentPermissionMode = "w", taskConversation, "do it",
				"plan"
		}, "permission mode"},
		"a NUL in the prompt": {nodeapi.CommandWorkspaceLaunch, func(c *nodeapi.WorkspaceCommand) {
			c.Name, c.AgentConversation, c.AgentPrompt = "w", taskConversation, "do\x00it"
		}, "no NUL"},
	} {
		r, host := homesRunner(t, nil, &recordingHomes{})

		cmd := aLaunch()
		c.change(&cmd)

		res := r.WorkspaceCommand(t.Context(), c.kind, cmd, false)
		if res.OK || !strings.Contains(res.Error, c.want) || len(host.specs()) != 0 {
			t.Errorf("%s: answered %+v after %d launches, want it refused saying %q before any", name, res,
				len(host.specs()), c.want)
		}
	}
}

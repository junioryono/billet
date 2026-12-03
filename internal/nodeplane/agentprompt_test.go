package nodeplane

import (
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

const promptConversation = "0f6c2b8e-3a4d-4c1e-9b7a-2d5e8f1a6c3b"

// A SCHEDULED RUN'S PROMPT IS HANDED ONLY TO A PROCESS AT ITS WIRE (#1321): one a version behind,
// which would decode the launch leniently and drop it, is never handed the launch, and its
// caller is told which wire it needs.
func TestAPromptIsHandedOnlyToAProcessAtItsWire(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(incarnation string, version int) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, incarnation
		node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true}

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register %s: %v", incarnation, err)
		}
	}

	launch := nodeapi.WorkspaceCommand{Compute: "c1", Workspace: "w1", Repository: "acme/web", Snapshot: "gold-1",
		Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}}, Name: "nightly-20261207-0900",
		AgentConversation: promptConversation, AgentPrompt: "Fix the flaky test.",
		AgentPermissionMode: nodeapi.AgentAcceptEdits}

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceLaunch, launch,
				WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register("behind", nodeapi.VersionAgentPrompt-1)
	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "behind"); err != nil || took {
		t.Fatalf("a process a version behind was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "this command needs "+strconv.Itoa(nodeapi.VersionAgentPrompt)) {
		t.Fatalf("a prompt a process a version behind was not handed answered %+v, want its wire named", res)
	}

	register("at", nodeapi.VersionAgentPrompt)
	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "at")
	if err != nil || !took || cmd.Workspace == nil || cmd.Workspace.AgentPrompt != launch.AgentPrompt ||
		cmd.Workspace.AgentPermissionMode != nodeapi.AgentAcceptEdits {
		t.Fatalf("a process at the wire polled %+v, %t, %v, want the prompt and its mode", cmd, took, err)
	}

	if err := p.Result("n1", "at", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the launch answered %+v", res)
	}
}

// A PROMPT RIDES ONLY A CREATE'S LAUNCH THAT BEGINS ITS CONVERSATION, within its bounds, and a
// mode only beside it; the plane refuses any other before it is queued.
func TestAPromptRidesOnlyALaunchThatBeginsItsConversation(t *testing.T) {
	t.Parallel()

	ok := nodeapi.WorkspaceCommand{Name: "w", AgentConversation: promptConversation, AgentPrompt: "do it"}

	if why := refusedHomeFields(nodeapi.CommandWorkspaceLaunch, ok); why != "" {
		t.Fatalf("a launch's prompt was refused: %s", why)
	}

	for name, c := range map[string]struct {
		kind nodeapi.CommandKind
		body nodeapi.WorkspaceCommand
	}{
		"on a fork":   {nodeapi.CommandWorkspaceFork, ok},
		"on a resume": {nodeapi.CommandWorkspaceResume, ok},
		"with no conversation": {nodeapi.CommandWorkspaceLaunch,
			nodeapi.WorkspaceCommand{Name: "w", AgentPrompt: "do it"}},
		"on a resumed conversation": {nodeapi.CommandWorkspaceLaunch, nodeapi.WorkspaceCommand{Name: "w",
			AgentConversation: promptConversation, AgentResume: true, AgentPrompt: "do it"}},
		"a mode with no prompt": {nodeapi.CommandWorkspaceLaunch, nodeapi.WorkspaceCommand{Name: "w",
			AgentConversation: promptConversation, AgentPermissionMode: nodeapi.AgentBypass}},
		"a mode outside the set": {nodeapi.CommandWorkspaceLaunch, nodeapi.WorkspaceCommand{Name: "w",
			AgentConversation: promptConversation, AgentPrompt: "do it", AgentPermissionMode: "default"}},
		"past its bound": {nodeapi.CommandWorkspaceLaunch, nodeapi.WorkspaceCommand{Name: "w",
			AgentConversation: promptConversation, AgentPrompt: strings.Repeat("a", nodeapi.MaxAgentPrompt+1)}},
	} {
		if why := refusedHomeFields(c.kind, c.body); why == "" {
			t.Errorf("a prompt %s was not refused", name)
		}
	}
}

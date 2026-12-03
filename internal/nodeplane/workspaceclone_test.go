package nodeplane

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// A CLONE, AND THE QUESTION OF WHAT BECAME OF ONE, GO ONLY TO A PROCESS THAT KNOWS THEM
// (VersionWorkspaceClone, #1150): neither is handed to a process a version behind, which
// would start the workspace without its clone or answer as if none was asked, and each is
// handed whole to one at the clone's wire. A clone on any command but a launch, or at a
// ref the guest refuses, is refused before anything is queued.
func TestACloneGoesOnlyToAProcessThatKnowsIt(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(version int, incarnation string) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, incarnation

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register at %d: %v", version, err)
		}
	}

	launch := nodeapi.WorkspaceCommand{Compute: "c1", Repository: "acme/web", Snapshot: "gold-1",
		Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}},
		Clone:   &nodeapi.WorkspaceClone{Ref: "main"}, Deliveries: nodeapi.WorkspaceDeliveries{aToken()}}
	status := nodeapi.WorkspaceCommand{Compute: "c1", Workspace: strings.Repeat("a", 32)}

	send := func(kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand) chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", kind, body, WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register(nodeapi.VersionWorkspaceClone-1, "older")

	for kind, body := range map[nodeapi.CommandKind]nodeapi.WorkspaceCommand{
		nodeapi.CommandWorkspaceLaunch: launch, nodeapi.CommandWorkspaceClone: status,
	} {
		answered := send(kind, body)

		if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
			t.Fatalf("a process below the clone's wire was handed %s, %t, %v", cmd.Kind, took, err)
		}

		if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") {
			t.Fatalf("the %s an older process was not handed answered %+v, want not delivered", kind, res)
		}
	}

	// AT THE TOKEN'S RECEIVER'S WIRE, above the clone's: the launch carries the token its
	// clone is made with (#1191).
	register(max(nodeapi.VersionWorkspaceClone, nodeapi.VersionTokenReceiver), "current")

	for kind, body := range map[nodeapi.CommandKind]nodeapi.WorkspaceCommand{
		nodeapi.CommandWorkspaceLaunch: launch, nodeapi.CommandWorkspaceClone: status,
	} {
		answered := send(kind, body)

		cmd, took, err := p.Poll(t.Context(), "n1", "current")
		if err != nil || !took || cmd.Kind != kind || cmd.Workspace == nil ||
			(kind == nodeapi.CommandWorkspaceLaunch && (cmd.Workspace.Clone == nil || cmd.Workspace.Clone.Ref != "main")) {
			t.Fatalf("a process at the clone's wire polled %+v, %t, %v, want the %s whole", cmd, took, err, kind)
		}

		if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
			t.Fatalf("result: %v", err)
		}

		if res := <-answered; !res.OK {
			t.Fatalf("the %s answered %+v", kind, res)
		}
	}

	for name, c := range map[string]struct {
		kind nodeapi.CommandKind
		ref  string
	}{
		"a resume's":                {nodeapi.CommandWorkspaceResume, "main"},
		"a fork's":                  {nodeapi.CommandWorkspaceFork, "main"},
		"a ref git reads as a flag": {nodeapi.CommandWorkspaceLaunch, "--upload-pack=x"},
	} {
		body := launch
		body.Clone = &nodeapi.WorkspaceClone{Ref: c.ref}

		if _, _, err := p.WorkspaceCommand(t.Context(), "n1", c.kind, body, WorkspaceDispatch{}); err == nil ||
			!strings.Contains(err.Error(), "clone") {
			t.Errorf("%s clone was queued: %v", name, err)
		}
	}

	// A CLONE WITHOUT A TOKEN IS A START NOTHING ACTED ON, never queued.
	tokenless := launch
	tokenless.Deliveries = nil

	res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceLaunch, tokenless, WorkspaceDispatch{})
	if err != nil || res.Workspace == nil || !res.Workspace.NotAttempted || !strings.Contains(res.Error, "no repository token") {
		t.Errorf("a clone with no token answered %+v, %v; want a start nothing acted on", res, err)
	}

	if cmd, took, err := p.Poll(t.Context(), "n1", "current"); err != nil || took {
		t.Errorf("a clone with no token was queued: %s, %t, %v", cmd.Kind, took, err)
	}
}

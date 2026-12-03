package nodeplane

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// A FULL EGRESS, AND A DENY LIST, GO ONLY TO A PROCESS THAT APPLIES THEM
// (VersionWorkspacePublic, #1320): a process a version behind would start a full workspace
// as a list of nothing and drop a deny list leniently, so neither launch is handed to one,
// whatever the dispatch's own floor, and each is handed whole to one at the wire.
func TestAFullEgressOrADenyListGoesOnlyToAProcessThatAppliesIt(t *testing.T) {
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

	launches := map[string]nodeapi.WorkspaceCommand{
		"full": {Compute: "c1", Repository: "acme/web", Snapshot: "gold-1",
			Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}, Public: true}},
		"denied": {Compute: "c1", Repository: "acme/web", Snapshot: "gold-1",
			Network: &nodeapi.WorkspaceNetwork{Allow: []string{"a.example.com"}, PreviewPorts: []uint16{},
				Deny: []string{"203.0.113.7/32"}}},
	}

	send := func(body nodeapi.WorkspaceCommand) chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceLaunch, body,
				WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register(nodeapi.VersionWorkspacePublic-1, "older")

	for name, body := range launches {
		answered := send(body)

		if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
			t.Fatalf("%s: a process below wire %d was handed %s, %t, %v", name, nodeapi.VersionWorkspacePublic,
				cmd.Kind, took, err)
		}

		if res := <-answered; res.OK || !strings.Contains(res.Error, fmt.Sprintf("this command needs %d",
			nodeapi.VersionWorkspacePublic)) {
			t.Fatalf("%s: the launch an older process was not handed answered %+v, want it refused for its wire",
				name, res)
		}
	}

	// THE CONTROL: a launch carrying neither goes to the older process, so the refusals above are
	// the fields' doing.
	plain := launches["denied"]
	plain.Network = &nodeapi.WorkspaceNetwork{Allow: []string{"a.example.com"}, PreviewPorts: []uint16{}}
	answered := send(plain)

	cmd, took, err := p.Poll(t.Context(), "n1", "older")
	if err != nil || !took || cmd.Workspace == nil {
		t.Fatalf("a plain launch was not handed to a process below wire %d: %+v, %t, %v",
			nodeapi.VersionWorkspacePublic, cmd, took, err)
	}

	if err := p.Result("n1", "older", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the plain launch answered %+v", res)
	}

	register(nodeapi.VersionWorkspacePublic, "current")

	for name, body := range launches {
		answered := send(body)

		cmd, took, err := p.Poll(t.Context(), "n1", "current")
		if err != nil || !took || cmd.Workspace == nil || cmd.Workspace.Network == nil ||
			cmd.Workspace.Network.Public != body.Network.Public ||
			!slices.Equal(cmd.Workspace.Network.Deny, body.Network.Deny) {
			t.Fatalf("%s: a process at wire %d polled %+v, %t, %v, want the launch whole", name,
				nodeapi.VersionWorkspacePublic, cmd, took, err)
		}

		if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
			t.Fatalf("result: %v", err)
		}

		if res := <-answered; !res.OK {
			t.Fatalf("%s: the launch answered %+v", name, res)
		}
	}
}

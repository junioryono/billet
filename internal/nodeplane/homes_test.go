package nodeplane

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

func aHome() nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryHome, Home: &nodeapi.HomeDelivery{
		Backend: nodeapi.HomeBackendCephFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7}}}
}

// A NODE THAT CANNOT GIVE A WORKSPACE ITS HOME IS RECORDED AS RUNNING NONE (#513), so
// placement never gives it one that would start homeless; and one registered below the
// homes' wire provisions none, whatever it says.
func TestANodeWithoutTheHomesBackendIsRecordedAsRunningNoWorkspace(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		backend string
		version int
		homes   []nodeapi.HomeBackend
		runs    bool
	}{
		"no homes configured":         {"", nodeapi.VersionHomes, nil, true},
		"the backend provisioned":     {nodeapi.HomeBackendCephFS, nodeapi.VersionHomes, []nodeapi.HomeBackend{{Kind: "cephfs"}}, true},
		"no backend provisioned":      {nodeapi.HomeBackendCephFS, nodeapi.VersionHomes, nil, false},
		"said below the homes' wire":  {nodeapi.HomeBackendCephFS, nodeapi.VersionHomes - 1, []nodeapi.HomeBackend{{Kind: "cephfs"}}, false},
		"no homes, below their wire":  {"", nodeapi.VersionHomes - 1, nil, true},
		"another backend provisioned": {nodeapi.HomeBackendCephFS, nodeapi.VersionHomes, []nodeapi.HomeBackend{{Kind: "efs"}}, false},
	} {
		registrar := &recordingRegistrar{}
		p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(registrar),
			WithHomesBackend(c.backend))

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion = c.version, nodeapi.MinVersion
		node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Store: "ceph:fsid/pool", Homes: c.homes}

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("%s: register: %v", name, err)
		}

		registrar.mu.Lock()
		runs := registrar.last.RunsWorkspaces
		registrar.mu.Unlock()

		if runs != c.runs {
			t.Errorf("%s: recorded as running workspaces %t, want %t", name, runs, c.runs)
		}
	}
}

// A START CARRIES A HOME EXACTLY WHEN THIS PLANE'S WORKSPACES HAVE ONE, ON ITS BACKEND, AND
// A HOME TO LET GO OF ONLY ON A DESTROY: anything else is answered not attempted, before
// anything is queued.
func TestAHomeIsRefusedWhereItDoesNotBelong(t *testing.T) {
	t.Parallel()

	launch := func(deliveries ...nodeapi.WorkspaceDelivery) nodeapi.WorkspaceCommand {
		return nodeapi.WorkspaceCommand{Compute: "c1", Repository: "acme/web",
			Network: &nodeapi.WorkspaceNetwork{}, Deliveries: deliveries}
	}

	efs := aHome()
	efs.Home = &nodeapi.HomeDelivery{Backend: "efs", Owner: efs.Home.Owner}

	for name, c := range map[string]struct {
		backend string
		kind    nodeapi.CommandKind
		body    nodeapi.WorkspaceCommand
		says    string
	}{
		"a start without its home": {nodeapi.HomeBackendCephFS, nodeapi.CommandWorkspaceLaunch, launch(),
			"never start without one"},
		"a home where none is configured": {"", nodeapi.CommandWorkspaceLaunch, launch(aHome()),
			`homes are on ""`},
		"a home on another backend": {nodeapi.HomeBackendCephFS, nodeapi.CommandWorkspaceLaunch, launch(efs),
			"refused"},
		"a home on a deliver": {nodeapi.HomeBackendCephFS, nodeapi.CommandWorkspaceDeliver,
			nodeapi.WorkspaceCommand{Compute: "c1", Deliveries: nodeapi.WorkspaceDeliveries{aHome()}},
			"only a workspace's start"},
		"a home to let go of on a launch": {nodeapi.HomeBackendCephFS, nodeapi.CommandWorkspaceLaunch,
			func() nodeapi.WorkspaceCommand { b := launch(aHome()); b.Home = aHome().Home; return b }(),
			"only a workspace's destroy"},
		"a destroy's home with no owner": {nodeapi.HomeBackendCephFS, nodeapi.CommandWorkspaceDestroy,
			nodeapi.WorkspaceCommand{Compute: "c1", Home: &nodeapi.HomeDelivery{Backend: nodeapi.HomeBackendCephFS}},
			"positive id"},
	} {
		p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
			WithHomesBackend(c.backend))

		res, _, err := p.WorkspaceCommand(t.Context(), "n1", c.kind, c.body, WorkspaceDispatch{})
		if err != nil || res.OK || !strings.Contains(res.Error, c.says) || res.Workspace == nil ||
			!res.Workspace.NotAttempted {
			t.Errorf("%s = %+v, %v; want it answered not attempted saying %q", name, res, err, c.says)
		}
	}
}

// A DESTROY THAT LETS GO OF A HOME GOES ONLY TO A PROCESS THAT DOES (VersionHomes): an older
// one would destroy the VMM and leave its key behind.
func TestADestroyNamingAHomeGoesOnlyToAProcessThatTakesIt(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second), WithHomesBackend(nodeapi.HomeBackendCephFS))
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

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceDestroy,
				nodeapi.WorkspaceCommand{Compute: "c1", Home: aHome().Home}, WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register(nodeapi.VersionHomes-1, "older")
	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
		t.Fatalf("a process below the homes' wire was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") {
		t.Fatalf("a destroy an older process was not handed answered %+v, want not delivered", res)
	}

	register(nodeapi.VersionHomes, "current")
	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "current")
	if err != nil || !took || cmd.Workspace == nil || cmd.Workspace.Home == nil ||
		cmd.Workspace.Home.Owner.User != 7 {
		t.Fatalf("a process at the homes' wire polled %+v, %t, %v, want the destroy naming its home", cmd, took, err)
	}

	if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true,
		Workspace: &nodeapi.WorkspaceResult{Stopped: true}}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the destroy answered %+v", res)
	}
}

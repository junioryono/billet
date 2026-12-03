package app

import (
	"errors"
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A FULL WORKSPACE IS PLACED, AND STARTED, ONLY WHERE EVERY PUBLIC DESTINATION IS APPLIED (#1320):
// no host below VersionWorkspacePublic is given one, a start whose host's process is older waits
// for one that is not, and its launch asks for every public destination with no list, at that
// wire.
func TestAFullWorkspaceIsPlacedAndStartedOnlyWhereItIsApplied(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}, Level: config.EgressFull}}

	ctl, a, wire, _, _ := controllerOnLedger(t, cfg)
	g := capturedGolden(t, ctl, a, wire, nil, nodeapi.Version)

	create := func(name string) (workspace.Workspace, error) {
		return ctl.Create(ctx, workspacectl.CreateRequest{
			Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: name, GoldenID: g.ID, By: "test",
		})
	}

	// THE ONLY HOST IS REGISTERED BELOW IT: nothing is placed.
	registerAt(t, a, wire, nodeapi.VersionWorkspacePublic-1)
	passes(t, ctl, 2)

	if ws, err := create("early"); !errors.Is(err, alloc.ErrNoCapacity) {
		t.Fatalf("a full workspace on a host below wire %d answered %+v (%v), want no capacity",
			nodeapi.VersionWorkspacePublic, ws, err)
	}

	if open, err := a.OpenWorkspaces(ctx); err != nil || len(open) != 0 {
		t.Fatalf("a refused full create recorded %d workspaces (%v)", len(open), err)
	}

	// REGISTERED AGAIN AT IT, its fingerprint for the golden's image asked again by a pass.
	registerAt(t, a, wire, nodeapi.VersionWorkspacePublic)
	passes(t, ctl, 2)

	ws, err := create("full")
	if err != nil {
		t.Fatalf("Create on a host at wire %d: %v", nodeapi.VersionWorkspacePublic, err)
	}

	// ITS HOST'S PROCESS IS OLDER NOW: the start waits, nothing sent.
	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspacePublic - 1}
	wire.mu.Unlock()

	passes(t, ctl, 3)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
		t.Fatalf("a full workspace's start was sent %d times to a process below wire %d", n,
			nodeapi.VersionWorkspacePublic)
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateCreating {
		t.Fatalf("a full start waiting on its host's process is %s (%v), want still creating", got.State, err)
	}

	wire.mu.Lock()
	wire.wires = nil
	wire.mu.Unlock()

	passes(t, ctl, 3)

	launch := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch)
	if launch.Network == nil || !launch.Network.Public || len(launch.Network.Allow) != 0 {
		t.Errorf("a full workspace's launch carried %+v, want every public destination and no list", launch.Network)
	}

	wire.mu.Lock()
	floor := wire.floors[nodeapi.CommandWorkspaceLaunch]
	wire.mu.Unlock()

	if floor < nodeapi.VersionWorkspacePublic {
		t.Errorf("a full workspace's launch was dispatched at wire %d, below %d", floor, nodeapi.VersionWorkspacePublic)
	}

	recorded, err := a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if n, err := workspace.ParseNetwork(recorded.Network); err != nil || n.Level != config.EgressFull {
		t.Errorf("the workspace recorded %+v (%v), want its level full", n, err)
	}

	// A FORK RUNS ON ITS SOURCE'S HOST: refused there while that host is below it, nothing
	// recorded, and admitted once it is not.
	if recorded.State != workspace.StateRunning {
		t.Fatalf("the full workspace is %s, want running before it is forked", recorded.State)
	}

	// ITS FINGERPRINT ASKED AGAIN, so only its wire can refuse the fork.
	registerAt(t, a, wire, nodeapi.VersionWorkspacePublic-1)
	passes(t, ctl, 2)

	before, err := a.OpenWorkspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if fork, err := ctl.Fork(ctx, ws.ID, "early-fork", "", "test"); !errors.Is(err, alloc.ErrNoCapacity) {
		t.Errorf("a full workspace's fork on a host below wire %d answered %+v (%v), want no capacity",
			nodeapi.VersionWorkspacePublic, fork, err)
	}

	if after, err := a.OpenWorkspaces(ctx); err != nil || len(after) != len(before) {
		t.Errorf("a refused full fork recorded %d workspaces, from %d (%v)", len(after), len(before), err)
	}

	registerAt(t, a, wire, nodeapi.VersionWorkspacePublic)
	passes(t, ctl, 2)

	if _, err := ctl.Fork(ctx, ws.ID, "fork", "", "test"); err != nil {
		t.Errorf("a full workspace's fork on a host at wire %d: %v", nodeapi.VersionWorkspacePublic, err)
	}

	// ITS SUSPEND GOES ONLY TO A PROCESS AT THE WORKSPACES' WIRE, read again at its dispatch.
	requestAndPass(t, ctl, recorded, workspace.RequestSuspend)

	wire.mu.Lock()
	floor, asked := wire.floors[nodeapi.CommandWorkspaceSuspend]
	wire.mu.Unlock()

	if !asked || floor < nodeapi.VersionWorkspacePublic {
		t.Errorf("a workspace's suspend was dispatched at wire %d (asked %t), below %d", floor, asked,
			nodeapi.VersionWorkspacePublic)
	}
}

// THE OPERATOR'S DENY LIST IS EVERY WORKSPACE'S, AND ONLY A NODE AT VersionWorkspacePublic
// APPLIES IT (#1320): a limited workspace is placed only on a host at it while one is
// configured, a start whose host's process is older waits, and its launch carries the list
// beside its own, at that wire.
func TestADeniedNetworkIsPlacedAndStartedOnlyWhereItIsApplied(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	deny := []string{"203.0.113.7/32"}
	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"a.example.com"}},
			Level: config.EgressLimited, Deny: deny}}

	ctl, a, wire, _, _ := controllerOnLedger(t, cfg)
	g := capturedGolden(t, ctl, a, wire, nil, nodeapi.Version)

	create := func(name string) (workspace.Workspace, error) {
		return ctl.Create(ctx, workspacectl.CreateRequest{
			Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: name, GoldenID: g.ID, By: "test",
		})
	}

	registerAt(t, a, wire, nodeapi.VersionWorkspacePublic-1)
	passes(t, ctl, 2)

	if ws, err := create("early"); !errors.Is(err, alloc.ErrNoCapacity) {
		t.Fatalf("a workspace under a deny list on a host below wire %d answered %+v (%v), want no capacity",
			nodeapi.VersionWorkspacePublic, ws, err)
	}

	registerAt(t, a, wire, nodeapi.VersionWorkspacePublic)
	passes(t, ctl, 2)

	ws, err := create("limited")
	if err != nil {
		t.Fatalf("Create on a host at wire %d: %v", nodeapi.VersionWorkspacePublic, err)
	}

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspacePublic - 1}
	wire.mu.Unlock()

	passes(t, ctl, 3)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
		t.Fatalf("a start under a deny list was sent %d times to a process below wire %d", n,
			nodeapi.VersionWorkspacePublic)
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateCreating {
		t.Fatalf("a start under a deny list waiting on its host's process is %s (%v), want still creating",
			got.State, err)
	}

	wire.mu.Lock()
	wire.wires = nil
	wire.mu.Unlock()

	passes(t, ctl, 3)

	launch := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch)
	if launch.Network == nil || launch.Network.Public || !slices.Equal(launch.Network.Deny, deny) ||
		!slices.Contains(launch.Network.Allow, "a.example.com") {
		t.Errorf("a launch under a deny list carried %+v, want its own list and the deny list", launch.Network)
	}

	wire.mu.Lock()
	floor := wire.floors[nodeapi.CommandWorkspaceLaunch]
	wire.mu.Unlock()

	if floor < nodeapi.VersionWorkspacePublic {
		t.Errorf("a launch under a deny list was dispatched at wire %d, below %d", floor,
			nodeapi.VersionWorkspacePublic)
	}
}

package app

import (
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// homesConfig is the controllers' configuration with every workspace's home on cephfs.
func homesConfig() *config.WorkspacesConfig {
	return &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}},
		Homes:   &config.HomesConfig{Backend: config.HomesBackendCephFS}}
}

// homeSent is the home each command of kind carried, as a delivery or as the home its
// destroy lets go of, nil for one that carried none.
func (w *scriptedWire) homeSent(kind nodeapi.CommandKind) []*nodeapi.HomeDelivery {
	w.mu.Lock()
	defer w.mu.Unlock()

	var out []*nodeapi.HomeDelivery

	for idx := range w.asked {
		c := &w.asked[idx]
		if c.Kind != kind {
			continue
		}

		home := c.Workspace.Home

		for _, d := range c.Workspace.Deliveries {
			if d.Kind == nodeapi.DeliveryHome {
				home = d.Home
			}
		}

		out = append(out, home)
	}

	return out
}

// A WORKSPACE STARTS WITH ITS OWNER'S HOME, NAMED BY GITHUB'S IDS, AND ITS DESTROY LETS GO
// OF IT (#513): the launch carries the home and the workspace's name its agent's session
// is titled by, and the destroy names the same home, so its node revokes the compute's key.
func TestAWorkspaceStartsWithItsHomeAndItsDestroyLetsGoOfIt(t *testing.T) {
	t.Parallel()

	clock := &tokenClock{t: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	access := &tokenAccess{clock: clock}
	ctl, a, wire := controllerWith(t, homesConfig(), workspacectl.WithWriteAccess(access),
		workspacectl.WithClock(clock.now))
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomes}

	ws := runningWorkspace(t, ctl, a)

	recorded, err := a.Workspace(t.Context(), ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	launched := wire.homeSent(nodeapi.CommandWorkspaceLaunch)
	if len(launched) != 1 || launched[0] == nil || launched[0].Backend != nodeapi.HomeBackendCephFS ||
		launched[0].Owner.Org != recorded.OrganisationID || launched[0].Owner.User != recorded.OwnerID ||
		recorded.OwnerID <= 0 {
		t.Fatalf("the launch carried home %+v, want the owner's by ids %d/%d", launched, recorded.OrganisationID,
			recorded.OwnerID)
	}

	wire.mu.Lock()
	name := ""

	for _, c := range wire.asked {
		if c.Kind == nodeapi.CommandWorkspaceLaunch {
			name = c.Workspace.Name
		}
	}
	wire.mu.Unlock()

	if name != ws.Name {
		t.Errorf("the launch named the agent's session %q, want the workspace's %q", name, ws.Name)
	}

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatalf("request a destroy: %v", err)
	}

	passes(t, ctl, 3)

	// THE WORKSPACE'S DESTROY NAMES ITS HOME; the golden builder's, which no owner's home
	// ever reached, names none.
	named := 0

	for _, home := range wire.homeSent(nodeapi.CommandWorkspaceDestroy) {
		if home == nil {
			continue
		}

		named++

		if *home != *launched[0] {
			t.Errorf("the destroy named home %+v, want the launch's %+v", home, launched[0])
		}
	}

	if named == 0 {
		t.Error("no destroy named the workspace's home, so its node would never revoke the compute's key")
	}
}

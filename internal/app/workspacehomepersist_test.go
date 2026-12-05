package app

import (
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// A START CARRIES THE DIRECTORIES ITS OWNER'S HOME PERSISTS, AND A WORKSPACE WHOSE NODE OR
// GOLDEN PREDATES THEM SAYS WHY, STARTED ALL THE SAME (#1339): a launch to a node at the wire
// names them beside its home, one below it names none and is recorded node_predates, a guest
// older than their links is recorded golden_predates, and one that links them clears it.
func TestAStartCarriesItsHomesPersistedDirectoriesAndSaysWhyNot(t *testing.T) {
	t.Parallel()

	persist := []string{".aws/sso", ".config/gcloud"}

	for _, tc := range []struct {
		name    string
		wire    int
		unheld  bool
		persist []string
		carried []string
		want    workspace.HomePersistRefusal
	}{
		{"a node at the wire whose guest links them", nodeapi.VersionHomePersist, false, persist, persist, ""},
		{"a node below the wire", nodeapi.VersionHomePersist - 1, false, persist, nil,
			workspace.HomePersistNodePredates},
		{"a guest older than their links", nodeapi.VersionHomePersist, true, persist, persist,
			workspace.HomePersistGoldenPredates},
		{"a deployment that persists nothing", nodeapi.VersionHomePersist - 1, true, nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctl, a, wire, cfg := conversationControllerOf(t, &renamedAccess{})
			cfg.Homes.Persist = tc.persist

			registerAt(t, a, wire, tc.wire)

			wire.mu.Lock()
			wire.wires = map[string]int{ctlNode: tc.wire}
			wire.persistUnheld = tc.unheld
			wire.mu.Unlock()

			ws := createdWorkspace(t, ctl, a, "persisting")
			passes(t, ctl, 2)

			launch := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch)

			var home *nodeapi.HomeDelivery

			for _, d := range launch.Deliveries {
				if d.Kind == nodeapi.DeliveryHome {
					home = d.Home
				}
			}

			if home == nil {
				t.Fatal("the launch carried no home")
			}

			if !slices.Equal(home.Persist, tc.carried) {
				t.Errorf("the launch's home persists %q, want %q", home.Persist, tc.carried)
			}

			// A LIST RIDES ONLY A DISPATCH FENCED TO THE WIRE THAT CARRIES IT, so a process
			// registered older since is sent nothing; one carrying none is not held to it.
			wire.mu.Lock()
			floor := wire.floors[nodeapi.CommandWorkspaceLaunch]
			wire.mu.Unlock()

			// EXACTLY THE WIRE THAT CARRIES IT, nothing of this start's raising it further.
			if carried := len(tc.carried) > 0; (carried && floor != nodeapi.VersionHomePersist) ||
				(!carried && floor >= nodeapi.VersionHomePersist) {
				t.Errorf("the launch carrying %q was dispatched at a floor of %d", tc.carried, floor)
			}

			got := workspaceRow(t, a, ws.ID)
			if got.HomePersistRefusal != tc.want {
				t.Fatalf("the workspace records %q, want %q", got.HomePersistRefusal, tc.want)
			}

			if tc.want != "" {
				if why := got.HomePersistRefusal.Describe(got.GoldenID); !strings.HasPrefix(why, "home persists nothing") {
					t.Errorf("the refusal is described %q", why)
				}
			}
		})
	}
}

// A HOME'S PERSIST REFUSAL IS ONE OF ITS CLOSED REASONS, recorded by the controller from its
// start's answer and cleared with the zero reason; anything else is refused unwritten.
func TestAHomePersistRefusalIsAClosedReasonAndClears(t *testing.T) {
	t.Parallel()

	ctl, a, wire, cfg := conversationControllerOf(t, &renamedAccess{})
	cfg.Homes.Persist = []string{".aws/sso"}

	wire.mu.Lock()
	wire.persistUnheld = true
	wire.mu.Unlock()

	first := createdWorkspace(t, ctl, a, "first")
	passes(t, ctl, 2)

	if got := workspaceRow(t, a, first.ID).HomePersistRefusal; got != workspace.HomePersistGoldenPredates {
		t.Fatalf("a guest older than the links recorded %q", got)
	}

	if err := a.SetWorkspaceHomePersistRefusal(t.Context(), first.ID, "nonsense"); err == nil {
		t.Error("a reason outside the closed set was recorded")
	}

	if err := a.SetWorkspaceHomePersistRefusal(t.Context(), first.ID, ""); err != nil {
		t.Fatalf("clearing the refusal: %v", err)
	}

	if got := workspaceRow(t, a, first.ID).HomePersistRefusal; got != "" {
		t.Errorf("a cleared refusal reads %q", got)
	}
}

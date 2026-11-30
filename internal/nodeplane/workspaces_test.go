package nodeplane

import (
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
)

// WHAT A NODE CAN DO WITH WORKSPACES COUNTS ONLY AT THE WIRE THAT CARRIES THEIR
// COMMANDS: a capability a pairing below it sends is dropped, so nothing places a
// workspace on a node the plane will never send one.
func TestAWorkspaceCapabilityCountsOnlyAtTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	said := &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool"}

	if got := negotiatedWorkspaces(said, nodeapi.VersionWorkspaces-1); got != (nodeapi.WorkspaceCapability{}) {
		t.Fatalf("a capability negotiated at %d was kept: %+v", nodeapi.VersionWorkspaces-1, got)
	}

	if got := negotiatedWorkspaces(said, nodeapi.VersionWorkspaces); got != *said {
		t.Fatalf("a capability negotiated at %d was %+v, want %+v", nodeapi.VersionWorkspaces, got, *said)
	}

	if got := negotiatedWorkspaces(nil, nodeapi.VersionWorkspaces); got != (nodeapi.WorkspaceCapability{}) {
		t.Fatalf("a registration that said nothing has a capability: %+v", got)
	}
}

// A WORKSPACE COMMAND IS NEVER QUEUED FOR A NODE THE PLANE DOES NOT KNOW, and says
// that nothing acted on it, so a start asked of a host that went away between being
// chosen and being asked keeps what it would have used; a kind that is not one is
// refused before anything is queued.
func TestAWorkspaceCommandNamesARegisteredNodeAndAWorkspaceKind(t *testing.T) {
	t.Parallel()

	p := New(nil, "test-deployment", time.Minute)

	res, took, err := p.WorkspaceCommand(t.Context(), "nowhere", nodeapi.CommandWorkspaceResume,
		nodeapi.WorkspaceCommand{}, WorkspaceDispatch{})
	if err != nil {
		t.Fatalf("a command for an unregistered node failed: %v", err)
	}

	if res.OK || res.Workspace == nil || !res.Workspace.NotAttempted || took != "" ||
		!strings.Contains(res.Error, "not registered") {
		t.Fatalf("a command for an unregistered node answered %+v taken by %q, want not attempted, "+
			"saying it is not registered", res, took)
	}

	if _, _, err := p.WorkspaceCommand(t.Context(), "nowhere", nodeapi.CommandLaunch,
		nodeapi.WorkspaceCommand{}, WorkspaceDispatch{}); err == nil {
		t.Fatalf("a job launch was accepted as a workspace command")
	}

	if _, ok := p.WorkspaceTargetOf("nowhere"); ok {
		t.Fatalf("an unregistered node is a workspace target")
	}
}

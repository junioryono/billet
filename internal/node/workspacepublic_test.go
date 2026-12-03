package node

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// A FULL WORKSPACE'S START IS EVERY PUBLIC DESTINATION AND NOTHING ELSE (#1320): its spec's egress
// is the public policy, listed so its rules come back after a restart; and a public network that
// names a list as well says something the plane did not mean, and starts nothing.
func TestAFullWorkspacesStartIsEveryPublicDestination(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.WorkspaceCommand{
		Workspace: "fedcba9876543210fedcba9876543210", Repository: "acme/widgets",
		Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{3000}, Public: true},
	}

	spec, err := workspaceSpec("billet-x", cmd, provider.WorkspaceDeliveries{}, HomeAttachment{}, nil)
	if err != nil {
		t.Fatalf("workspaceSpec: %v", err)
	}

	if !spec.Egress.IsPublic() || !spec.Egress.Listed() {
		t.Errorf("a full workspace's egress is %+v, want the public policy, listed", spec.Egress)
	}

	cmd.Network.Public = false

	if spec, err = workspaceSpec("billet-x", cmd, provider.WorkspaceDeliveries{}, HomeAttachment{}, nil); err != nil ||
		spec.Egress.IsPublic() {
		t.Errorf("a workspace that is not full started with %+v (%v)", spec.Egress, err)
	}

	cmd.Network.Public, cmd.Network.Allow = true, []string{"example.com"}

	if _, err := workspaceSpec("billet-x", cmd, provider.WorkspaceDeliveries{}, HomeAttachment{}, nil); err == nil ||
		!strings.Contains(err.Error(), "names a list as well") {
		t.Errorf("a public network naming a list answered %v, want refused", err)
	}
}

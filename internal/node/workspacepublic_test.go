package node

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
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

// THE OPERATOR'S DENY LIST IS A WORKSPACE'S AT EVERY LEVEL, BESIDE ITS HOME'S STORAGE (#1320): a
// full workspace with a cephfs home is the public policy refused the deny list and reaching its
// storage, a limited one keeps its list beside the deny list, and an entry that is not a network
// starts nothing.
func TestADenyListIsAWorkspacesAtEveryLevel(t *testing.T) {
	t.Parallel()

	deny := []netip.Prefix{netip.MustParsePrefix("203.0.113.7/32")}
	storage := []netip.Prefix{netip.MustParsePrefix("10.70.0.0/24")}
	home := HomeAttachment{Guest: agentauth.GuestHome{Kind: agentauth.HomeKindCephFS}, Storage: storage}

	cmd := nodeapi.WorkspaceCommand{
		Workspace: "fedcba9876543210fedcba9876543210", Repository: "acme/widgets",
		Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}, Public: true,
			Deny: []string{"203.0.113.7/32"}},
	}

	spec, err := workspaceSpec("billet-x", cmd, provider.WorkspaceDeliveries{}, home, nil)
	if err != nil {
		t.Fatalf("workspaceSpec: %v", err)
	}

	if !spec.Egress.IsPublic() || !slices.Equal(spec.Egress.Deny(), deny) || !slices.Equal(spec.Egress.Storage(), storage) {
		t.Errorf("a full workspace with a home and a deny list started public %v, deny %v, storage %v",
			spec.Egress.IsPublic(), spec.Egress.Deny(), spec.Egress.Storage())
	}

	cmd.Network.Public, cmd.Network.Allow = false, []string{"example.com"}

	spec, err = workspaceSpec("billet-x", cmd, provider.WorkspaceDeliveries{}, HomeAttachment{}, nil)
	if err != nil || spec.Egress.IsPublic() || !spec.Egress.AllowsName("example.com") ||
		!slices.Equal(spec.Egress.Deny(), deny) {
		t.Errorf("a limited workspace with a deny list started %+v (%v)", spec.Egress, err)
	}

	cmd.Network.Deny = []string{"203.0.113.7"}

	if _, err := workspaceSpec("billet-x", cmd, provider.WorkspaceDeliveries{}, HomeAttachment{}, nil); err == nil ||
		!strings.Contains(err.Error(), `deny list's "203.0.113.7" is not a network`) {
		t.Errorf("a deny entry that is not a network answered %v, want refused", err)
	}
}

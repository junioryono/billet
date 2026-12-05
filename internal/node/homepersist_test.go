package node

import (
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// A START'S PERSISTED DIRECTORIES REACH ITS SPEC ONLY BESIDE A HOME ATTACHED (#1339): they
// are kept only in a home, so a start whose home was not attached names none to its guest.
func TestAStartsPersistedDirectoriesReachItsSpecOnlyWithItsHome(t *testing.T) {
	t.Parallel()

	persist := []string{".aws/sso", ".config/gcloud"}
	cmd := nodeapi.WorkspaceCommand{
		Workspace: "fedcba9876543210fedcba9876543210", Repository: "acme/widgets",
		Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}},
		Deliveries: nodeapi.WorkspaceDeliveries{{Kind: nodeapi.DeliveryHome, Home: &nodeapi.HomeDelivery{
			Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7}, Persist: persist,
		}}},
	}

	home := HomeAttachment{Guest: agentauth.GuestHome{Kind: agentauth.HomeKindNFS}}

	spec, err := workspaceSpec("billet-x", cmd, provider.WorkspaceDeliveries{}, home, nil)
	if err != nil {
		t.Fatalf("workspaceSpec: %v", err)
	}

	if !slices.Equal(spec.Workspace.HomePersist, persist) {
		t.Errorf("a start with its home attached names %q, want %q", spec.Workspace.HomePersist, persist)
	}

	// A COPY, never the command's own slice, so nothing the provider does reaches it.
	spec.Workspace.HomePersist[0] = ".changed"
	if cmd.Deliveries[0].Home.Persist[0] != ".aws/sso" {
		t.Error("the spec's list is the command's own slice")
	}

	if spec, err = workspaceSpec("billet-x", cmd, provider.WorkspaceDeliveries{}, HomeAttachment{}, nil); err != nil ||
		len(spec.Workspace.HomePersist) != 0 {
		t.Errorf("a start with no home attached names %q (%v), want none", spec.Workspace.HomePersist, err)
	}
}

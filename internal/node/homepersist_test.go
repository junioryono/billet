package node

import (
	"slices"
	"strings"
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

// ONLY A LAUNCH OR A FORK NAMES WHAT A HOME PERSISTS (#1339): a resume restores its own
// suspension, and a renewal hands a running guest a credential alone, so either naming a list
// is refused, and a launch or a fork naming one is taken.
func TestOnlyALaunchOrAForkNamesWhatAHomePersists(t *testing.T) {
	t.Parallel()

	home := func(persist []string) nodeapi.WorkspaceCommand {
		d := anEFSHomeDelivery("ASIAEXAMPLEEXAMPLE12")
		d.Home.Persist = persist

		return nodeapi.WorkspaceCommand{Deliveries: nodeapi.WorkspaceDeliveries{d}}
	}

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceLaunch, nodeapi.CommandWorkspaceFork} {
		if _, req, err := deliveriesOf(kind, home([]string{".aws/sso"})); err != nil || req == nil {
			t.Errorf("a %s naming a list was refused: %v", kind, err)
		}
	}

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceResume, nodeapi.CommandWorkspaceDeliver} {
		if _, _, err := deliveriesOf(kind, home([]string{".aws/sso"})); err == nil ||
			!strings.Contains(err.Error(), "only a launch or a fork does") {
			t.Errorf("a %s naming a list answered %v, want refused", kind, err)
		}

		if _, req, err := deliveriesOf(kind, home(nil)); err != nil || req == nil {
			t.Errorf("a %s naming no list was refused: %v", kind, err)
		}
	}
}

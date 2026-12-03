package node

import (
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// A WORKSPACE'S START NAMES THE GOLDEN IT RESTORES (#518), from the snapshot its command
// names, which is the golden's id; a resume, which names no snapshot, names no golden, and
// nor does a snapshot that is no id.
func TestAWorkspaceStartNamesTheGoldenItRestores(t *testing.T) {
	t.Parallel()

	const golden = "0123456789abcdef0123456789abcdef"

	cmd := nodeapi.WorkspaceCommand{
		Workspace: "fedcba9876543210fedcba9876543210", Repository: "acme/widgets", Snapshot: golden,
		Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{3000}},
	}

	spec, err := workspaceSpec("billet-x", cmd, provider.WorkspaceDeliveries{}, HomeAttachment{}, nil)
	if err != nil {
		t.Fatalf("workspaceSpec: %v", err)
	}

	if spec.Workspace.GoldenID != golden {
		t.Errorf("a launch's spec names golden %q, want %q", spec.Workspace.GoldenID, golden)
	}

	cmd.Snapshot = ""

	if spec, err = workspaceSpec("billet-x", cmd, provider.WorkspaceDeliveries{}, HomeAttachment{}, nil); err != nil {
		t.Fatalf("workspaceSpec: %v", err)
	}

	if spec.Workspace.GoldenID != "" {
		t.Errorf("a start naming no snapshot names golden %q", spec.Workspace.GoldenID)
	}

	// A SNAPSHOT THAT IS NO GOLDEN'S ID NAMES NO GOLDEN, rather than one its guest refuses:
	// short, upper-case, or of the right length with a character no id has.
	for _, snapshot := range []string{"gold-1", "0123456789ABCDEF0123456789ABCDEF", "0123456789abcdef0123456789abcdeg"} {
		cmd.Snapshot = snapshot

		if spec, err = workspaceSpec("billet-x", cmd, provider.WorkspaceDeliveries{}, HomeAttachment{}, nil); err != nil {
			t.Fatalf("workspaceSpec: %v", err)
		}

		if spec.Workspace.GoldenID != "" {
			t.Errorf("a start naming snapshot %s names golden %q", snapshot, spec.Workspace.GoldenID)
		}
	}
}

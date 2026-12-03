package firecracker

import (
	"testing"
)

// A WORKSPACE'S METADATA NAMES THE GOLDEN IT IS RESTORED FROM, which its guest writes in
// what it says of which workspace it is (#518), and names none when the start restores no
// golden (a resume), rather than an empty value a guest could take for one.
func TestAWorkspacesMetadataNamesItsGolden(t *testing.T) {
	t.Parallel()

	const golden = "0123456789abcdef0123456789abcdef"

	spec := aCheckoutSpec(t)
	spec.Workspace.GoldenID = golden

	doc, err := metadata(spec)
	if err != nil {
		t.Fatalf("metadata: %v", err)
	}

	if got := metadataValue(doc, "golden"); got != golden {
		t.Errorf("the metadata names golden %q, want %q", got, golden)
	}

	if got := metadataValue(doc, "workspace"); got != theWorkspaceID {
		t.Errorf("the metadata names workspace %q, want %q", got, theWorkspaceID)
	}

	spec.Workspace.GoldenID = ""

	if doc, err = metadata(spec); err != nil {
		t.Fatalf("metadata: %v", err)
	}

	if _, present := billetKeys(doc)["golden"]; present {
		t.Error("a start that restores no golden names one in its metadata")
	}
}

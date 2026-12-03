package nodeclient

import (
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
)

// WHAT A NODE PUBLISHES OF WORKSPACES ONLY GROWS (#1302): a reading that adds to it is
// taken and answers that it grew; one that adds nothing, says less, or names another store
// changes nothing.
func TestAPublishedWorkspaceCapabilityOnlyGrows(t *testing.T) {
	t.Parallel()

	w := newWorkspaceCapability(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Builds: true})

	if w.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Builds: true}) {
		t.Fatal("a reading that adds nothing was taken as a gain")
	}

	if !w.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, Browsers: true,
		Homes: []nodeapi.HomeBackend{{Kind: "cephfs"}}}) {
		t.Fatal("a reading that can now run workspaces was not taken as a gain")
	}

	got := w.get()
	if !got.Runs || !got.Builds || !got.Browsers || !got.ServesHome("cephfs") {
		t.Fatalf("the published capability = %+v, want what it had and what it gained", got)
	}

	for name, reading := range map[string]*nodeapi.WorkspaceCapability{
		"less":          {Store: "ceph:s/p"},
		"nothing":       nil,
		"another store": {Store: "ceph:t/p", Suspends: true, Forks: true},
	} {
		if w.gain(reading) {
			t.Errorf("a reading of %s was taken as a gain", name)
		}
	}

	if got := w.get(); !got.Runs || !got.Browsers || got.Suspends {
		t.Fatalf("the published capability after readings that add nothing = %+v", got)
	}

	// A NODE THAT PUBLISHED NOTHING PUBLISHES WHAT IT CAN DO ONCE IT CAN.
	empty := newWorkspaceCapability(nil)
	if empty.get() != nil || !empty.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true}) ||
		!empty.get().Runs {
		t.Fatalf("a node that published nothing = %+v", empty.get())
	}

	// AND WHAT A CALLER IS HANDED IS ITS OWN.
	handed := w.get()
	handed.Runs = false

	if !w.get().Runs {
		t.Fatal("a caller changed the published capability through what it was handed")
	}
}

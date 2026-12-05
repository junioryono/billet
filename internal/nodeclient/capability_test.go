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

// EACH THING A NODE CAN COME TO DO IS A GAIN ON ITS OWN (#1302), and a node awaits its host's
// readiness until running workspaces and browser sessions are both published.
func TestEachWorkspaceCapabilityIsAGainOnItsOwn(t *testing.T) {
	t.Parallel()

	for name, now := range map[string]*nodeapi.WorkspaceCapability{
		"runs":     {Store: "ceph:s/p", Runs: true},
		"builds":   {Store: "ceph:s/p", Builds: true},
		"suspends": {Store: "ceph:s/p", Suspends: true},
		"forks":    {Store: "ceph:s/p", Forks: true},
		"browsers": {Store: "ceph:s/p", Browsers: true},
		"a home":   {Store: "ceph:s/p", Homes: []nodeapi.HomeBackend{{Kind: "cephfs"}}},
	} {
		w := newWorkspaceCapability(&nodeapi.WorkspaceCapability{Store: "ceph:s/p"})
		if !w.gain(now) {
			t.Errorf("a reading that adds %s was not taken as a gain", name)
		}
	}

	// ONE THAT SUSPENDS FORKS TOO, and says so by Suspends alone.
	w := newWorkspaceCapability(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Forks: true})
	w.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Suspends: true})

	if got := w.get(); !got.Suspends || got.Forks {
		t.Errorf("a node that came to suspend = %+v, want Suspends alone", got)
	}

	for name, c := range map[string]struct {
		published *nodeapi.WorkspaceCapability
		awaiting  bool
	}{
		"nothing":       {nil, true},
		"runs alone":    {&nodeapi.WorkspaceCapability{Runs: true}, true},
		"browsers only": {&nodeapi.WorkspaceCapability{Browsers: true}, true},
		"both":          {&nodeapi.WorkspaceCapability{Runs: true, Browsers: true}, false},
		"both, its own address unlearned": {&nodeapi.WorkspaceCapability{Runs: true, Browsers: true,
			OwnAddress: nodeapi.OwnAddressUnlearned}, true},
		"both, its own address refused": {&nodeapi.WorkspaceCapability{Runs: true, Browsers: true,
			OwnAddress: nodeapi.OwnAddressRefused}, false},
	} {
		if got := newWorkspaceCapability(c.published).awaiting(); got != c.awaiting {
			t.Errorf("a node that published %s awaits %t, want %t", name, got, c.awaiting)
		}
	}
}

// AN OWN ADDRESS LEARNED IS A GAIN, AND ONE ONCE PUBLISHED STAYS (#1437): a node that said it
// had learned none says it refuses one once it does, and a later reading that has learned none
// says less than is true.
func TestAnOwnAddressLearnedIsAGainThatStays(t *testing.T) {
	t.Parallel()

	w := newWorkspaceCapability(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true,
		OwnAddress: nodeapi.OwnAddressUnlearned})

	if w.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, OwnAddress: nodeapi.OwnAddressUnlearned}) {
		t.Fatal("a reading that still learned none was taken as a gain")
	}

	if !w.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, OwnAddress: nodeapi.OwnAddressRefused}) {
		t.Fatal("a reading that learned its own address was not taken as a gain")
	}

	if got := w.get(); got.OwnAddress != nodeapi.OwnAddressRefused {
		t.Fatalf("the published own address = %q, want refused", got.OwnAddress)
	}

	// A NODE THAT SAID NOTHING BECAUSE IT RAN NO WORKSPACE YET SAYS WHAT IT CAN NOW, and goes on
	// asking until it has learned an address: its readiness and its probe come apart.
	late := newWorkspaceCapability(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Builds: true})
	if !late.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, Browsers: true,
		OwnAddress: nodeapi.OwnAddressUnlearned}) || late.get().OwnAddress != nodeapi.OwnAddressUnlearned ||
		!late.awaiting() {
		t.Fatalf("a node that came to run workspaces with no address learned published %+v, awaiting %v",
			late.get(), late.awaiting())
	}

	if !late.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, Browsers: true,
		OwnAddress: nodeapi.OwnAddressRefused}) || late.get().OwnAddress != nodeapi.OwnAddressRefused || late.awaiting() {
		t.Fatalf("after it learned one it published %+v, awaiting %v", late.get(), late.awaiting())
	}

	for _, reading := range []string{nodeapi.OwnAddressUnlearned, ""} {
		if w.gain(&nodeapi.WorkspaceCapability{Store: "ceph:s/p", Runs: true, OwnAddress: reading}) {
			t.Errorf("a reading saying %q was taken as a gain", reading)
		}

		if got := w.get(); got.OwnAddress != nodeapi.OwnAddressRefused {
			t.Fatalf("after a reading saying %q the published own address = %q", reading, got.OwnAddress)
		}
	}
}

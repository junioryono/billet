package firecracker

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/junioryono/billet/internal/egress"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/provider"
)

// theSession is a browser session's id, which its namespace is named for too.
const theSession = "fedcba9876543210fedcba9876543210"

// aBrowserSpec is a browser session's launch that should succeed: a restore in a namespace
// of its own with no volume and no port, its egress watched.
func aBrowserSpec() provider.Spec {
	spec := aRestoreSpec()
	spec.Workload, spec.JITConfig = provider.WorkloadBrowser, ""
	spec.Egress = egress.Observe()
	spec.Workspace = &provider.WorkspaceSpec{WorkspaceID: theSession}
	spec.Browser = &provider.BrowserSpec{SessionID: theSession}

	return spec
}

// launchBrowser launches spec from gold-1 against a fake VMM, answering the VMM the restore
// started (nil when none was).
func launchBrowser(t *testing.T, h *harness, spec provider.Spec, want provider.SnapshotEvidence) (*fakeVMM, error) {
	t.Helper()

	var vmm *fakeVMM

	h.mu.Lock()
	h.onJailer = func(id string) { vmm = h.serveVMM(t, id) }
	h.mu.Unlock()

	_, err := h.p.LaunchBrowser(t.Context(), spec, "gold-1", want)

	return vmm, err
}

// A BROWSER SESSION IS A RESTORE IN A NAMESPACE OF ITS OWN, TOLD IT IS ONE (#1022): it
// answers only once its fork is recorded proved unique and released, it takes no checkout
// and nothing of a store's volumes, and its metadata asks for its engine and carries
// nothing of a job's or a workspace's: no registration, no checkout, no terminal.
func TestABrowserSessionIsARestoreToldItIsOne(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	vmm, err := launchBrowser(t, h, aBrowserSpec(), want)
	if err != nil {
		t.Fatalf("LaunchBrowser: %v", err)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || !res.Released || !res.Unique.proved() || res.Workspace == nil || res.Checkout != "" {
		t.Fatalf("the session's record says released %t, proved %t, namespace %t, checkout %q (%v)", res.Released,
			res.Unique.proved(), res.Workspace != nil, res.Checkout, err)
	}

	if calls := h.disk.calledVolumes(); len(calls) != 0 {
		t.Errorf("the store was asked about volumes for a browser session: %q", calls)
	}

	body, ok := vmm.bodyPut("/mmds")
	if !ok {
		t.Fatal("the restore placed no metadata")
	}

	latest, latestOK := body["latest"].(map[string]any)
	meta, metaOK := latest["meta-data"].(map[string]any)

	billet, ok := meta["billet"].(map[string]any)
	if !latestOK || !metaOK || !ok {
		t.Fatalf("the restore's metadata has no latest/meta-data/billet: %v", body)
	}

	if billet["workload"] != "browser" || billet["guest-browser"] != "1" || billet["session"] != theSession {
		t.Errorf("the session's metadata is %v, want it named a browser session asking for its engine", billet)
	}

	for _, key := range []string{"jit-config", "command", "cache-token", "guest-attach", "checkout-dir",
		"repository", "workspace", checkoutBytesKey} {
		if _, has := billet[key]; has {
			t.Errorf("a browser session's metadata carries %s", key)
		}
	}

	// ASKED AGAIN, IT FINISHES WITHOUT A SECOND RESTORE.
	h.mu.Lock()
	h.onJailer = func(string) { t.Error("a launch asked again started a jailer") }
	h.mu.Unlock()

	if _, err := h.p.LaunchBrowser(t.Context(), aBrowserSpec(), "gold-1", want); err != nil {
		t.Errorf("LaunchBrowser asked again: %v", err)
	}
}

// A BROWSER SESSION'S FORK REACHES NOTHING UNTIL IT IS PROVED AND RELEASED (#938, #1070):
// its namespace is held when its release is written and opened only over a record that says
// proved and released, and every engine port, CDP's and the live view's, is refused until
// then; the hold's alone is reached.
func TestABrowserSessionsForkReachesNothingUntilProvedAndReleased(t *testing.T) {
	t.Parallel()

	h, host := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)
	spec := aBrowserSpec()

	var openedEarly, heldAtRelease atomic.Bool

	host.mu.Lock()
	host.onInside = func(script string) {
		if !wayOut(script) {
			return
		}

		if res, err := resourcesOf(h.p.jailFor(spec.Name)); err != nil || !res.Released || !res.Unique.proved() {
			openedEarly.Store(true)
		}
	}
	host.mu.Unlock()

	h.hold.mu.Lock()
	h.hold.beforeRelease = func(string) {
		host.mu.Lock()
		defer host.mu.Unlock()

		scripts := host.insideScripts
		heldAtRelease.Store(len(scripts) > 0 && !wayOut(scripts[len(scripts)-1]))
	}
	h.hold.mu.Unlock()

	if _, err := launchBrowser(t, h, spec, want); err != nil {
		t.Fatalf("LaunchBrowser: %v", err)
	}

	if openedEarly.Load() || !heldAtRelease.Load() {
		t.Errorf("the session's namespace opened early %t, held at its release %t; want held until proved",
			openedEarly.Load(), heldAtRelease.Load())
	}

	// UNRELEASED, NO ENGINE PORT IS REACHED.
	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.Released = false
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	for _, port := range []int{guestbrowser.ControlPort, guestbrowser.CDPPort, guestbrowser.ViewPort,
		guestbrowser.InputPort} {
		if _, err := h.p.DialGuest(t.Context(), theInstance, port); !errors.Is(err, provider.ErrWorkspaceNotRunning) {
			t.Errorf("DialGuest to an unreleased session's port %d = %v, want it refused before any dial", port, err)
		}
	}
}

// A BROWSER FORK NEVER PROVED OR NEVER RELEASED IS ENDED AND RESTORED AFRESH: it holds its
// golden's identity, and nothing in it is anyone's to keep.
func TestABrowserForkNeverProvedIsRestoredAfresh(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*resources){
		"never recorded released": func(res *resources) { res.Released = false },
		"no proof":                func(res *resources) { res.Unique = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _ := checkoutHarness(t)
			want := publishWorkspaceGolden(t, h)
			j := h.p.jailFor(theInstance)

			if _, err := launchBrowser(t, h, aBrowserSpec(), want); err != nil {
				t.Fatalf("LaunchBrowser: %v", err)
			}

			res, err := resourcesOf(j)
			if err != nil {
				t.Fatal(err)
			}

			change(&res)

			if err := h.p.writeResources(j, res); err != nil {
				t.Fatal(err)
			}

			proofs := countEvents(h.hold.events(), "unique "+theInstance)

			if vmm, err := launchBrowser(t, h, aBrowserSpec(), want); err != nil || vmm == nil {
				t.Fatalf("a launch asked again = %v, want the fork restored afresh", err)
			}

			if got := countEvents(h.hold.events(), "unique "+theInstance); got != proofs+1 {
				t.Errorf("the launch asked %d proofs, want the fresh fork's one", got-proofs)
			}

			after, err := resourcesOf(j)
			if err != nil || !after.Released || !after.Unique.proved() {
				t.Errorf("the fresh fork's record says released %t, proved %t (%v)", after.Released,
					after.Unique.proved(), err)
			}
		})
	}
}

// A BROWSER SESSION THAT IS NOT ONE IS REFUSED BEFORE ANYTHING IS MADE: a volume, a preview
// port, a registration, no namespace, no session, a session and a namespace of two ids, or
// no egress at all.
func TestABrowserSessionThatIsNotOneIsRefusedBeforeAnythingIsMade(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*provider.Spec){
		"a volume":           func(s *provider.Spec) { s.Workspace.Volume = "workspace-" + theSession },
		"a preview port":     func(s *provider.Spec) { s.Workspace.PreviewPorts = []uint16{3000} },
		"a registration":     func(s *provider.Spec) { s.JITConfig = "jit" },
		"no namespace":       func(s *provider.Spec) { s.Workspace = nil },
		"no session":         func(s *provider.Spec) { s.Browser = nil },
		"two ids":            func(s *provider.Spec) { s.Workspace.WorkspaceID = "0123456789abcdef0123456789abcdef" },
		"no egress at all":   func(s *provider.Spec) { s.Egress = nil },
		"another workload":   func(s *provider.Spec) { s.Workload = provider.WorkloadWorkspace },
		"a session on a job": func(s *provider.Spec) { s.Workload, s.Workspace = provider.WorkloadJob, nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _ := checkoutHarness(t)
			want := publishWorkspaceGolden(t, h)

			spec := aBrowserSpec()
			change(&spec)

			h.mu.Lock()
			h.onJailer = func(string) { t.Error("a jailer was started for a refused session") }
			h.mu.Unlock()

			if _, err := h.p.LaunchBrowser(t.Context(), spec, "gold-1", want); err == nil {
				t.Error("LaunchBrowser accepted it")
			}

			if _, err := h.p.Restore(t.Context(), spec, "gold-1", want); err == nil {
				t.Error("Restore accepted it")
			}

			if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
				t.Errorf("a refused session left an instance (found %t, %v)", found, err)
			}
		})
	}
}

// A BROWSER SESSION'S LIST IS APPLIED AS A LIST: a spec carrying one is a listed guest, and
// its namespace refuses every internal range either way (workspacenet).
func TestABrowserSessionsListIsAppliedAsAList(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	spec := aBrowserSpec()
	spec.Egress = aList(t)

	if _, err := launchBrowser(t, h, spec, want); err != nil {
		t.Fatalf("LaunchBrowser: %v", err)
	}

	if !strings.Contains(h.everyArgument(), "nsenter") {
		t.Errorf("no namespace was made for the session:\n%s", h.everyArgument())
	}
}

// A NODE RUNS BROWSER SESSIONS ONLY WHERE ITS NETWORK CAN MAKE THEIR NAMESPACES: no range
// for their veths is not ready, and nothing of a checkout is asked.
func TestABrowserSessionIsReadyOnlyWhereItsNetworkIs(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)

	if err := h.p.BrowserReady(t.Context()); err != nil {
		t.Fatalf("BrowserReady on a node with a range: %v", err)
	}

	h.p.pool = netip.Prefix{}

	if err := h.p.BrowserReady(t.Context()); !errors.Is(err, provider.ErrWorkspaceNotReady) {
		t.Errorf("BrowserReady with no range = %v, want ErrWorkspaceNotReady", err)
	}

	if calls := h.disk.calledVolumes(); slices.ContainsFunc(calls, func(c string) bool { return c != "" }) {
		t.Errorf("readiness asked the store about volumes: %q", calls)
	}
}

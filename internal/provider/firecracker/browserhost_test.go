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
// of its own with no volume and no port, its egress a full workspace's (#1469).
func aBrowserSpec() provider.Spec {
	spec := aRestoreSpec()
	spec.Workload, spec.JITConfig = provider.WorkloadBrowser, ""
	spec.Egress = egress.Public()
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

	// AND OPENED ONCE RELEASED: a namespace held for ever would pass the two above.
	host.mu.Lock()
	scripts := slices.Clone(host.insideScripts)
	host.mu.Unlock()

	if len(scripts) < 2 || wayOut(scripts[0]) || !wayOut(scripts[len(scripts)-1]) {
		t.Errorf("the namespace's rules were applied %d times, the last open %t; want held, then open",
			len(scripts), len(scripts) > 0 && wayOut(scripts[len(scripts)-1]))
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

		if _, err := h.p.DialBrowser(t.Context(), theInstance, theSession, port); !errors.Is(err, provider.ErrWorkspaceNotRunning) {
			t.Errorf("DialBrowser to an unreleased session's port %d = %v, want it refused before any dial", port, err)
		}
	}

	// RELEASED, BUT NOT PROVED, IS NOT REACHED EITHER.
	res.Released, res.Unique = true, nil
	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.DialBrowser(t.Context(), theInstance, theSession, guestbrowser.CDPPort); !errors.Is(err,
		provider.ErrWorkspaceNotRunning) {
		t.Errorf("DialBrowser to a session released without its proof = %v, want it refused", err)
	}
}

// AN INSTANCE THAT IS NO BROWSER SESSION IS NEVER ONE'S: a fork in a namespace recorded as no
// session's, or another's, is not reached by the browser's dial, not finished, and not ended
// when it is found not executing; it is left as it is.
func TestAnInstanceThatIsNoBrowserSessionIsLeftAlone(t *testing.T) {
	t.Parallel()

	for name, other := range map[string]string{"a workspace's fork": "", "another session's": "0123456789abcdef0123456789abcdef"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _ := checkoutHarness(t)
			want := publishWorkspaceGolden(t, h)

			if _, err := launchBrowser(t, h, aBrowserSpec(), want); err != nil {
				t.Fatalf("LaunchBrowser: %v", err)
			}

			j := h.p.jailFor(theInstance)

			res, err := resourcesOf(j)
			if err != nil {
				t.Fatal(err)
			}

			res.Browser = other
			if err := h.p.writeResources(j, res); err != nil {
				t.Fatal(err)
			}

			// REFUSED AS NOT THIS SESSION'S, before any socket is reached.
			if _, err := h.p.DialBrowser(t.Context(), theInstance, theSession, guestbrowser.CDPPort); !errors.Is(err,
				provider.ErrNotWorkspace) {
				t.Errorf("DialBrowser to %s = %v, want ErrNotWorkspace", name, err)
			}

			h.mu.Lock()
			h.onJailer = func(string) { t.Error("a jailer was started over an instance that is not this session's") }
			h.mu.Unlock()

			if _, err := h.p.LaunchBrowser(t.Context(), aBrowserSpec(), "gold-1", want); !errors.Is(err, errNotThisSession) {
				t.Errorf("LaunchBrowser over %s = %v, want errNotThisSession", name, err)
			}

			// NOR ENDED AS A FORK NOT SERVED AS ITS START'S FULL WORKSPACE (#1469): asked with another
			// deny list, which this process does not serve it under.
			denied := aBrowserSpec()
			if denied.Egress, err = egress.Public().WithDeny([]netip.Prefix{
				netip.MustParsePrefix("198.51.100.0/24"),
			}); err != nil {
				t.Fatal(err)
			}

			if _, err := h.p.LaunchBrowser(t.Context(), denied, "gold-1", want); !errors.Is(err, errNotThisSession) {
				t.Errorf("LaunchBrowser over %s with another deny list = %v, want errNotThisSession", name, err)
			}

			if err := h.p.destroyUnproved(t.Context(), theInstance, theSession); !errors.Is(err, errNotThisSession) {
				t.Errorf("ending %s as this session's unproved fork = %v, want errNotThisSession", name, err)
			}

			if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
				t.Errorf("%s is found %t, running %t (%v), want it left running", name, found, inst != nil && inst.Running,
					err)
			}
		})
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

// A BROWSER SESSION'S FORK THIS PROCESS DOES NOT SERVE AS THE FULL WORKSPACE ITS START ASKS IS
// RESTORED AFRESH (#1469): one started with another deny list, or whose rules this process does
// not hold (an older node process's, started open), is never answered as the start a plane at
// wire 90 asks; one it serves so is only finished.
func TestABrowserForkNotServedAsAFullWorkspaceIsRestoredAfresh(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := launchBrowser(t, h, aBrowserSpec(), want); err != nil {
		t.Fatalf("LaunchBrowser: %v", err)
	}

	proofs := countEvents(h.hold.events(), "unique "+theInstance)

	// SERVED AS A FULL WORKSPACE, IT IS FINISHED, never restored.
	if vmm, err := launchBrowser(t, h, aBrowserSpec(), want); err != nil || vmm != nil {
		t.Fatalf("a launch asked again of a fork served as a full workspace = %v, restored %t; want it finished",
			err, vmm != nil)
	}

	// ASKED WITH ANOTHER DENY LIST, as a plane whose configuration changed asks it.
	denied := aBrowserSpec()

	var err error
	if denied.Egress, err = egress.Public().WithDeny([]netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}); err != nil {
		t.Fatal(err)
	}

	if vmm, err := launchBrowser(t, h, denied, want); err != nil || vmm == nil {
		t.Fatalf("a launch asked again with another deny list = %v, restored %t; want it restored afresh", err,
			vmm != nil)
	}

	if !h.p.egress.ServesPublic(theInstance, denied.Egress.Deny()) {
		t.Error("the fork restored with the deny list does not refuse it")
	}

	h.p.egress.Detach(t.Context(), theInstance)

	if vmm, err := launchBrowser(t, h, aBrowserSpec(), want); err != nil || vmm == nil {
		t.Fatalf("a launch asked again of a fork not served as a full workspace = %v, restored %t; want it "+
			"restored afresh", err, vmm != nil)
	}

	if got := countEvents(h.hold.events(), "unique "+theInstance); got != proofs+2 {
		t.Errorf("the launches asked %d proofs, want the two fresh forks' one each", got-proofs)
	}

	if !h.p.egress.ServesPublic(theInstance, nil) {
		t.Error("the fresh fork is not served as a full workspace")
	}

	// A FORK SERVED SO BY THE TIME ITS TEARDOWN HOLDS THE LOCK IS NOT ENDED, and still runs.
	if err := h.p.destroyUnserved(t.Context(), aBrowserSpec(), theSession); !errors.Is(err, errServedSince) {
		t.Errorf("ending a fork served as its start's full workspace = %v, want errServedSince", err)
	}

	if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
		t.Errorf("the fork is found %t, running %t (%v), want it left running", found, inst != nil && inst.Running, err)
	}
}

// A BROWSER SESSION THAT IS NOT ONE IS REFUSED BEFORE ANYTHING IS MADE: a volume, a preview
// port, a registration, no namespace, no session, a session and a namespace of two ids, or
// egress that is not a full workspace's: none, a list, open, or one reaching a storage network.
func TestABrowserSessionThatIsNotOneIsRefusedBeforeAnythingIsMade(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*provider.Spec){
		"a volume":         func(s *provider.Spec) { s.Workspace.Volume = "workspace-" + theSession },
		"a preview port":   func(s *provider.Spec) { s.Workspace.PreviewPorts = []uint16{3000} },
		"a registration":   func(s *provider.Spec) { s.JITConfig = "jit" },
		"no namespace":     func(s *provider.Spec) { s.Workspace = nil },
		"no session":       func(s *provider.Spec) { s.Browser = nil },
		"two ids":          func(s *provider.Spec) { s.Workspace.WorkspaceID = "0123456789abcdef0123456789abcdef" },
		"no egress at all": func(s *provider.Spec) { s.Egress = nil },
		"a list":           func(s *provider.Spec) { s.Egress = aList(t) },
		// REFUSED WHAT A WORKSPACE IS (#1469): open egress has no refusal of its own.
		"open egress": func(s *provider.Spec) { s.Egress = egress.Observe() },
		"a storage network": func(s *provider.Spec) {
			storage, err := egress.Public().WithStorage([]netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")})
			if err != nil {
				t.Fatal(err)
			}

			s.Egress = storage
		},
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

// A BROWSER SESSION'S FORK IS NEVER GIVEN A CHECKOUT: a workspace's launch under its name
// refuses it before the store is asked anything, and leaves it running.
func TestABrowserSessionsForkIsNeverGivenACheckout(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := launchBrowser(t, h, aBrowserSpec(), want); err != nil {
		t.Fatalf("LaunchBrowser: %v", err)
	}

	if _, err := h.p.LaunchWorkspace(t.Context(), aCheckoutSpec(t), "gold-1", want); err == nil {
		t.Fatal("a workspace's launch over a browser session's fork succeeded")
	}

	if calls := h.disk.calledVolumes(); len(calls) != 0 {
		t.Errorf("the store was asked %q for a browser session's fork", calls)
	}

	if inst, found, err := h.p.Find(t.Context(), theInstance); err != nil || !found || !inst.Running {
		t.Errorf("the session's fork is found %t (%v), want it left running", found, err)
	}
}

// A RECORD OF TWO OWNERS IS NO SESSION'S: a browser record whose namespace names another
// workspace, or which holds a checkout, is acted on by no session.
func TestARecordOfTwoOwnersIsNoSessions(t *testing.T) {
	t.Parallel()

	session := strings.Repeat("a", 32)
	ok := resources{Browser: session, Workspace: &workspaceRecord{WorkspaceID: session}}

	if !sessionsFork(ok, session) {
		t.Fatal("a session's own record is refused")
	}

	for name, res := range map[string]resources{
		"another session":          {Browser: strings.Repeat("b", 32), Workspace: &workspaceRecord{WorkspaceID: session}},
		"a namespace of another's": {Browser: session, Workspace: &workspaceRecord{WorkspaceID: strings.Repeat("b", 32)}},
		"no namespace":             {Browser: session},
		"a namespace of no one's":  {Browser: session, Workspace: &workspaceRecord{}},
		"a checkout":               {Browser: session, Workspace: &workspaceRecord{WorkspaceID: session}, Checkout: "vol"},
	} {
		if sessionsFork(res, session) {
			t.Errorf("a record with %s is taken as the session's", name)
		}
	}
}

package node

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// launchingHost is a backend that runs workspaces and records every launch it is
// asked for; the rest of the capability is never reached here.
type launchingHost struct {
	*fakeProvider

	mu       sync.Mutex
	launched []provider.Spec
	// tearsDown ends a launch of an instance that is there and not running, as the
	// firecracker provider does on proof, and answers its error.
	tearsDown bool
	// mayHoldData marks that teardown's error as one whose checkout may hold data.
	mayHoldData bool
}

var errUnused = errors.New("not reached by these tests")

func (h *launchingHost) WorkspaceReady(context.Context) error { return nil }

func (h *launchingHost) LaunchWorkspace(
	_ context.Context, spec provider.Spec, _ string, _ provider.SnapshotEvidence,
) (*provider.Instance, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.launched = append(h.launched, spec)

	if inst, ok := h.live[spec.Name]; ok && !inst.Running && h.tearsDown {
		delete(h.live, spec.Name)

		if h.mayHoldData {
			return nil, errors.Join(errors.New("it was not executing, and was torn down"),
				provider.ErrCheckoutMayHoldData)
		}

		return nil, errors.New("it was not executing, and was torn down")
	}

	return &provider.Instance{ID: spec.Name, Name: spec.Name, Running: true}, nil
}

func (h *launchingHost) specs() []provider.Spec {
	h.mu.Lock()
	defer h.mu.Unlock()

	return slices.Clone(h.launched)
}

func (h *launchingHost) SuspendWorkspace(context.Context, string, string) (provider.GenerationEvidence,
	provider.Teardown, error,
) {
	return provider.GenerationEvidence{}, provider.TeardownRequested, errUnused
}

func (h *launchingHost) ResumeWorkspace(context.Context, provider.Spec, provider.GenerationEvidence) (
	*provider.Instance, error,
) {
	return nil, errUnused
}

func (h *launchingHost) TakeView(context.Context, string, string) (string, error) {
	return "", errUnused
}

func (h *launchingHost) ReleaseView(context.Context, provider.CheckoutView) error { return errUnused }

func (h *launchingHost) ForkCheckout(context.Context, string, provider.CheckoutView, string) error {
	return errUnused
}

func (h *launchingHost) DiscardWorkspace(context.Context, string, string, []string) error {
	return errUnused
}

// aLaunch is a workspace's launch command naming its network.
func aLaunch() nodeapi.WorkspaceCommand {
	return nodeapi.WorkspaceCommand{
		Compute: strings.Repeat("b", workspace.IDLength), Provider: config.ProviderFirecracker,
		Workspace: strings.Repeat("c", workspace.IDLength), Volume: "workspace-" + strings.Repeat("c", workspace.IDLength),
		Image: "golden", VCPU: 2, Memory: config.GiB, Snapshot: "gold-1", Golden: &nodeapi.SnapshotEvidence{},
		Network: &nodeapi.WorkspaceNetwork{Allow: []string{"registry.npmjs.org"}, PreviewPorts: []uint16{3000}},
	}
}

func launchingRunner(t *testing.T, live map[string]*provider.Instance) (*Runner, *launchingHost) {
	t.Helper()

	if live == nil {
		live = map[string]*provider.Instance{}
	}

	host := &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker, live: live}}
	a, node := newAllocatorWithHost(t)

	return New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil), host
}

// A WORKSPACE IS STARTED WITH ITS NETWORK OR NOT AT ALL (#976): the list compiled into
// the spec's policy, listed, and the preview ports beside it; a command naming none, or
// a list that does not compile, starts nothing and says so.
func TestAWorkspaceIsStartedWithItsNetworkOrNotAtAll(t *testing.T) {
	t.Parallel()

	r, host := launchingRunner(t, nil)

	var out nodeapi.WorkspaceResult
	if err := r.workspaceLaunch(t.Context(), nodeapi.CommandWorkspaceLaunch, aLaunch(), &out); err != nil {
		t.Fatalf("workspaceLaunch: %v", err)
	}

	specs := host.specs()
	if len(specs) != 1 {
		t.Fatalf("the backend was asked for %d launches, want 1", len(specs))
	}

	spec := specs[0]
	if !spec.Egress.Listed() || !spec.Egress.AllowsName("registry.npmjs.org") || spec.Egress.AllowsName("evil.example") {
		t.Errorf("the spec's egress is not the workspace's list: listed %t", spec.Egress.Listed())
	}

	if spec.Workspace == nil || !slices.Equal(spec.Workspace.PreviewPorts, []uint16{3000}) {
		t.Errorf("the spec's preview ports are %+v, want [3000]", spec.Workspace)
	}

	for name, change := range map[string]func(*nodeapi.WorkspaceCommand){
		"no network":         func(c *nodeapi.WorkspaceCommand) { c.Network = nil },
		"an unread entry":    func(c *nodeapi.WorkspaceCommand) { c.Network.Allow = []string{"not a name!"} },
		"a port named twice": func(c *nodeapi.WorkspaceCommand) { c.Network.PreviewPorts = []uint16{3000, 3000} },
	} {
		r, host := launchingRunner(t, nil)

		cmd := aLaunch()
		change(&cmd)

		var out nodeapi.WorkspaceResult
		if err := r.workspaceLaunch(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, &out); err == nil {
			t.Errorf("%s: the launch succeeded", name)
		}

		if !out.NothingStarted || len(host.specs()) != 0 {
			t.Errorf("%s: nothing started %t, launches %d; want nothing asked of the backend", name,
				out.NothingStarted, len(host.specs()))
		}
	}
}

// A LAUNCH OF A WORKSPACE THAT ALREADY RUNS IS STILL ASKED OF THE BACKEND, which finishes
// what an earlier one did not (its checkout, #976), rather than answered started.
func TestALaunchOfARunningWorkspaceIsAskedToFinish(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	name := provider.InstanceName(cmd.Compute)

	r, host := launchingRunner(t, map[string]*provider.Instance{name: {ID: name, Name: name, Running: true}})

	var out nodeapi.WorkspaceResult
	if err := r.workspaceLaunch(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, &out); err != nil {
		t.Fatalf("workspaceLaunch: %v", err)
	}

	if len(host.specs()) != 1 {
		t.Fatalf("a running workspace's launch asked the backend %d times, want once", len(host.specs()))
	}
}

// A LAUNCH OF A WORKSPACE THERE AND NOT RUNNING IS THE BACKEND'S TO RECONCILE, never
// refused before it: the backend tears it down on proof, and only then is nothing
// started said, from a Find that no longer finds it.
func TestALaunchOfAStoppedWorkspaceIsReconciledByTheBackend(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	name := provider.InstanceName(cmd.Compute)

	r, host := launchingRunner(t, map[string]*provider.Instance{name: {ID: name, Name: name}})
	host.tearsDown = true

	var out nodeapi.WorkspaceResult
	if err := r.workspaceLaunch(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, &out); err == nil {
		t.Fatal("the launch of a stopped workspace succeeded")
	}

	if len(host.specs()) != 1 {
		t.Fatalf("a stopped workspace's launch asked the backend %d times, want once", len(host.specs()))
	}

	if !out.NothingStarted {
		t.Error("the backend tore the stopped workspace down and nothing started was not said")
	}
}

// A STOPPED WORKSPACE WHOSE CHECKOUT MAY HOLD DATA IS NEVER ANSWERED AS NOTHING STARTED,
// though the backend's teardown left nothing for Find: the plane would destroy it and
// discard the checkout its guest may have written to before an answer was lost.
func TestALaunchWhoseCheckoutMayHoldDataNeverSaysNothingStarted(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	name := provider.InstanceName(cmd.Compute)

	r, host := launchingRunner(t, map[string]*provider.Instance{name: {ID: name, Name: name}})
	host.tearsDown, host.mayHoldData = true, true

	var out nodeapi.WorkspaceResult
	if err := r.workspaceLaunch(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, &out); err == nil {
		t.Fatal("the launch of a stopped workspace succeeded")
	}

	if out.NothingStarted {
		t.Error("a launch whose checkout may hold data was answered as nothing started")
	}
}

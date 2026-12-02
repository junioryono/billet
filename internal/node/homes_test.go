package node

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
)

// homeKeyForTest is a cephx key's shape, which only the guest's document carries.
const homeKeyForTest = "AQC44AxriskDMBAAnzoEW5Htmi1EyFHMfKpYcA=="

// recordingHomes is a home backend that records what it attached and detached.
type recordingHomes struct {
	mu        sync.Mutex
	attached  []string
	detached  []string
	attachErr error
	detachErr error
}

func (h *recordingHomes) Attach(_ context.Context, compute string, req agentauth.HomeRequest) (HomeAttachment,
	error,
) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.attachErr != nil {
		return HomeAttachment{}, h.attachErr
	}

	h.attached = append(h.attached, compute+"/"+req.Backend)

	return HomeAttachment{
		Guest: agentauth.GuestHome{Kind: agentauth.HomeKindCephFS, Ceph: &agentauth.Home{
			FSID:     "3ca15a40-d93c-4e23-8289-ff75d0d39b85",
			Monitors: []netip.AddrPort{netip.MustParseAddrPort("10.20.0.5:3300")},
			FS:       "homes", Path: "/volumes/billet/h0/x", Entity: "billet-home-homes-billet-h0-" + compute,
			Key: homeKeyForTest,
		}},
		Storage: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/24")},
	}, nil
}

func (h *recordingHomes) Detach(_ context.Context, compute string, req agentauth.HomeRequest) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.detachErr != nil {
		return h.detachErr
	}

	h.detached = append(h.detached, compute+"/"+req.Backend)

	return nil
}

func (h *recordingHomes) seen() ([]string, []string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	return slices.Clone(h.attached), slices.Clone(h.detached)
}

func aHomeDelivery() nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryHome, Home: &nodeapi.HomeDelivery{
		Backend: nodeapi.HomeBackendCephFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7}}}
}

// homesRunner is a launching runner that provisions homes through homes.
func homesRunner(t *testing.T, live map[string]*provider.Instance, homes *recordingHomes) (*Runner, *launchingHost) {
	t.Helper()

	if live == nil {
		live = map[string]*provider.Instance{}
	}

	host := &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker, live: live}}
	a, node := newAllocatorWithHost(t)

	var opts []Option
	if homes != nil {
		opts = append(opts, WithHomes(map[string]HomeAttacher{nodeapi.HomeBackendCephFS: homes}))
	}

	return New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil, opts...), host
}

// A START CARRYING A HOME IS STARTED WITH IT (#513): attached for this compute before the
// backend is asked, its guest's document in the deliveries and its storage network in the
// guest's egress, beside the agent's name and conversation.
func TestAWorkspaceIsStartedWithItsOwnersHome(t *testing.T) {
	t.Parallel()

	homes := &recordingHomes{}
	r, host := homesRunner(t, nil, homes)

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}
	cmd.Name, cmd.AgentConversation = "feature-x", "550e8400-e29b-41d4-a716-446655440000"

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if !res.OK {
		t.Fatalf("a launch with a home answered %+v", res)
	}

	if attached, _ := homes.seen(); !slices.Equal(attached, []string{cmd.Compute + "/cephfs"}) {
		t.Errorf("attached %v, want the compute's own home", attached)
	}

	specs := host.specs()
	if len(specs) != 1 {
		t.Fatalf("launched %d specs", len(specs))
	}

	ws := specs[0].Workspace
	if ws.Deliveries.Home == nil || ws.Deliveries.Home.Ceph == nil || ws.Deliveries.Home.Ceph.Key.Reveal() != homeKeyForTest {
		t.Errorf("the spec carries the home %v", ws.Deliveries.Home)
	}

	if !slices.Equal(specs[0].Egress.Storage(), []netip.Prefix{netip.MustParsePrefix("10.20.0.0/24")}) {
		t.Errorf("the guest's egress reaches storage %v, want its home's network", specs[0].Egress.Storage())
	}

	if ws.Name != "feature-x" || ws.AgentConversation != cmd.AgentConversation {
		t.Errorf("the spec names the agent's start %q %q", ws.Name, ws.AgentConversation)
	}
}

// A START WHOSE HOME CANNOT BE ATTACHED IS NOT STARTED, AND IS ASKED AGAIN: could-not-tell,
// never a workspace launched homeless.
func TestAStartWhoseHomeCannotBeAttachedStartsNothing(t *testing.T) {
	t.Parallel()

	homes := &recordingHomes{attachErr: errors.New("the cluster did not answer")}
	r, host := homesRunner(t, nil, homes)

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if res.OK || !strings.Contains(res.Error, "attach the owner's home") {
		t.Fatalf("a launch whose home could not be attached answered %+v", res)
	}

	if len(host.specs()) != 0 {
		t.Errorf("the backend was asked to launch %d workspaces without their home", len(host.specs()))
	}
}

// A NODE THAT PROVISIONS NO HOME ON A START'S BACKEND REFUSES IT BEFORE ANYTHING IS ASKED
// OF THE BACKEND, as not attempted, so the plane places it again.
func TestANodeWithoutTheHomesBackendRefusesTheStart(t *testing.T) {
	t.Parallel()

	r, host := homesRunner(t, nil, nil)

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if res.OK || !res.Workspace.NotAttempted || !strings.Contains(res.Error, "provisions no home") {
		t.Fatalf("a launch with a home on a node with none answered %+v", res)
	}

	if len(host.specs()) != 0 {
		t.Error("the backend was asked to launch")
	}
}

// A DESTROY LETS GO OF THE COMPUTE'S HOME ONLY ONCE ITS VMM IS PROVED GONE, AND IS
// ANSWERED ONLY ONCE IT HAS: a detach that fails is an error, asked again.
func TestADestroyDetachesTheHomeOnceTheVMMIsGone(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("b", workspace.IDLength)
	name := provider.InstanceName(compute)
	home := aHomeDelivery().Home

	homes := &recordingHomes{}
	r, _ := homesRunner(t, map[string]*provider.Instance{name: {ID: name, Name: name, Running: true}}, homes)

	cmd := nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker, Home: home}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy, cmd, false)
	if !res.OK || !res.Workspace.Stopped {
		t.Fatalf("a destroy answered %+v", res)
	}

	if _, detached := homes.seen(); !slices.Equal(detached, []string{compute + "/cephfs"}) {
		t.Errorf("detached %v after the VMM was proved gone", detached)
	}

	// ASKED AGAIN, THE VMM IS ABSENT, AND THE HOME IS LET GO OF AGAIN: idempotent.
	res = r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy, cmd, false)
	if !res.OK || !res.Workspace.Stopped {
		t.Fatalf("a destroy asked again answered %+v", res)
	}

	homes.mu.Lock()
	homes.detachErr = errors.New("the key could not be read back")
	homes.mu.Unlock()

	res = r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy, cmd, false)
	if res.OK || !strings.Contains(res.Error, "detach") {
		t.Errorf("a destroy whose detach failed answered %+v, want an error the plane asks again on", res)
	}
}

// A DESTROY WHOSE VMM IS NOT PROVED GONE LETS GO OF NOTHING: the guest may still hold
// its home's mount.
func TestADestroyNotProvedLetsGoOfNoHome(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("b", workspace.IDLength)
	name := provider.InstanceName(compute)

	homes := &recordingHomes{}
	r, host := homesRunner(t, map[string]*provider.Instance{name: {ID: name, Name: name, Running: true}}, homes)
	host.asyncTeardown = true

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
		nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker, Home: aHomeDelivery().Home}, false)
	if !res.OK || res.Workspace.Stopped {
		t.Fatalf("an asynchronous destroy answered %+v", res)
	}

	if _, detached := homes.seen(); len(detached) != 0 {
		t.Errorf("a VMM only asked to stop had its home let go of: %v", detached)
	}
}

// WHAT A COMMAND MAY CARRY OF A HOME AND AN AGENT'S START IS CHECKED BEFORE ANYTHING
// RUNS: a home only on a start, at most one, the agent's start only on a start, a name
// the plane gives and a conversation that is a UUID.
func TestAHomeAndAnAgentsStartAreCheckedWhole(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		kind   nodeapi.CommandKind
		change func(*nodeapi.WorkspaceCommand)
		want   string
	}{
		"two homes": {nodeapi.CommandWorkspaceLaunch, func(c *nodeapi.WorkspaceCommand) {
			c.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery(), aHomeDelivery()}
		}, "two homes"},
		"a home on a deliver": {nodeapi.CommandWorkspaceDeliver, func(c *nodeapi.WorkspaceCommand) {
			c.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}
		}, "only a workspace's start"},
		"a destroy's home on a launch": {nodeapi.CommandWorkspaceLaunch, func(c *nodeapi.WorkspaceCommand) {
			c.Home = aHomeDelivery().Home
		}, "only a workspace's destroy"},
		"a name on a destroy": {nodeapi.CommandWorkspaceDestroy, func(c *nodeapi.WorkspaceCommand) {
			c.Name = "feature-x"
		}, "only a workspace's start"},
		"a name that is no label": {nodeapi.CommandWorkspaceLaunch, func(c *nodeapi.WorkspaceCommand) {
			c.Name = "Feature X"
		}, "workspace name"},
		"a conversation that is no UUID": {nodeapi.CommandWorkspaceLaunch, func(c *nodeapi.WorkspaceCommand) {
			c.Name, c.AgentConversation = "feature-x", "--continue"
		}, "lower-case UUID"},
		"a conversation with no name": {nodeapi.CommandWorkspaceLaunch, func(c *nodeapi.WorkspaceCommand) {
			c.AgentConversation = "550e8400-e29b-41d4-a716-446655440000"
		}, "lower-case UUID"},
	} {
		homes := &recordingHomes{}
		r, host := homesRunner(t, nil, homes)

		cmd := aLaunch()
		c.change(&cmd)

		res := r.WorkspaceCommand(t.Context(), c.kind, cmd, false)
		if res.OK || !res.Workspace.NotAttempted || !strings.Contains(res.Error, c.want) {
			t.Errorf("%s: answered %+v, want it refused saying %q", name, res, c.want)
		}

		if attached, _ := homes.seen(); len(attached) != 0 || len(host.specs()) != 0 {
			t.Errorf("%s: attached %v and launched %d before refusing", name, attached, len(host.specs()))
		}
	}
}

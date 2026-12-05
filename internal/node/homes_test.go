package node

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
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
	// where is what Where answers; empty is "cephfs homes/billet". whereErr fails it.
	where    string
	whereErr error
	// records is the runner's record directory, which Attach finds its compute's record
	// in, or notes unrecorded: what proves the record comes before anything is given.
	records    string
	unrecorded []string
	// owners is the owner each detach was asked for.
	owners []agentauth.Owner
	// failDetach fails the detach of the computes it names; whereAfterDetach, when set, is
	// what Where answers once a detach has run; wheres counts Where's answers.
	failDetach       map[string]bool
	whereAfterDetach string
	detachedOnce     bool
	wheres           int
	// whereAfterAttach, when set, is what Where answers once an attach has run; attempts
	// counts every detach asked, failed or not.
	whereAfterAttach string
	attachedOnce     bool
	attempts         int
	// givenWhere, when set, is where an attach says it gave its home.
	givenWhere string
	// onAttach, when set, runs as an attach gives its home, under h.mu.
	onAttach func(compute string)
	// keys are the cephfs homes each attach was handed, as the control plane provisioned them.
	keys []*agentauth.Home
}

func (h *recordingHomes) Where(context.Context) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.wheres++

	if h.whereErr != nil {
		return "", h.whereErr
	}

	return h.whereNow(), nil
}

// whereNow is where the homes are now, under h.mu.
func (h *recordingHomes) whereNow() string {
	switch {
	case h.detachedOnce && h.whereAfterDetach != "":
		return h.whereAfterDetach
	case h.attachedOnce && h.whereAfterAttach != "":
		return h.whereAfterAttach
	case h.where == "":
		return "cephfs homes/billet"
	}

	return h.where
}

func (h *recordingHomes) Attach(_ context.Context, compute string, req agentauth.HomeRequest) (HomeAttachment,
	error,
) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if _, err := os.Stat(filepath.Join(h.records, compute+".json")); h.records == "" || err != nil {
		h.unrecorded = append(h.unrecorded, compute)
	}

	if h.attachErr != nil {
		return HomeAttachment{}, h.attachErr
	}

	h.attachedOnce = true
	h.attached = append(h.attached, compute+"/"+req.Backend)
	h.keys = append(h.keys, req.Ceph)

	if h.onAttach != nil {
		h.onAttach(compute)
	}

	return HomeAttachment{
		Guest: agentauth.GuestHome{Kind: agentauth.HomeKindCephFS, Ceph: &agentauth.Home{
			FSID:     "3ca15a40-d93c-4e23-8289-ff75d0d39b85",
			Monitors: []netip.AddrPort{netip.MustParseAddrPort("10.20.0.5:3300")},
			FS:       "homes", Path: "/volumes/billet/h0/x", Entity: "billet-home-homes-billet-h0-" + compute,
			Key: homeKeyForTest,
		}},
		Storage: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/24")},
		Where:   h.givenAt(),
	}, nil
}

// givenAt is where an attach gives its home, under h.mu: where the homes were before it,
// or givenWhere when a test says the attach gave it elsewhere.
func (h *recordingHomes) givenAt() string {
	if h.givenWhere != "" {
		return h.givenWhere
	}

	if h.where == "" {
		return "cephfs homes/billet"
	}

	return h.where
}

func (h *recordingHomes) Detach(_ context.Context, compute string, req agentauth.HomeRequest) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.attempts++

	if h.detachErr != nil {
		return h.detachErr
	}

	if h.failDetach[compute] {
		return errors.New("the key could not be read back")
	}

	h.detachedOnce = true
	h.detached = append(h.detached, compute+"/"+req.Backend)
	h.owners = append(h.owners, req.Owner)

	return nil
}

func (h *recordingHomes) seen() ([]string, []string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	return slices.Clone(h.attached), slices.Clone(h.detached)
}

// aHomeDelivery is a cephfs home as the control plane hands one over (#1157): its owner,
// and the subvolume and key it authorized for the compute.
func aHomeDelivery() nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryHome, Home: &nodeapi.HomeDelivery{
		Backend: config.HomesCephFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7},
		Ceph: &nodeapi.CephHomeDelivery{FSID: "3ca15a40-d93c-4e23-8289-ff75d0d39b85",
			Monitors: []string{"10.20.0.5:3300"}, FS: "homes", Path: "/volumes/billet/h1/x",
			Entity: "billet-home-homes-billet-h1-c1", Key: nodeapi.NewCredential("AQBzZWNyZXR0aRAAMDEyMzQ1Njc4OWFiY2RlZg==")},
	}}
}

// aNamedHome is the home a destroy or a removal names: its backend and owner, no key.
func aNamedHome() *nodeapi.HomeDelivery {
	return &nodeapi.HomeDelivery{Backend: config.HomesCephFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7}}
}

// homesRunner is a launching runner that provisions homes through homes, recording
// them in a directory of the test's.
func homesRunner(t *testing.T, live map[string]*provider.Instance, homes *recordingHomes) (*Runner, *launchingHost) {
	t.Helper()

	return homesRunnerAt(t, live, homes, filepath.Join(t.TempDir(), "homes"))
}

// homesRunnerAt is homesRunner recording its homes in records.
func homesRunnerAt(t *testing.T, live map[string]*provider.Instance, homes *recordingHomes, records string,
) (*Runner, *launchingHost) {
	t.Helper()

	if live == nil {
		live = map[string]*provider.Instance{}
	}

	host := &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker, live: live}}
	a, node := newAllocatorWithHost(t)

	opts := []Option{WithHomes(nil, records)}
	if homes != nil {
		homes.mu.Lock()
		homes.records = records
		homes.mu.Unlock()

		opts = []Option{WithHomes(map[string]HomeAttacher{config.HomesCephFS: homes}, records)}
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

	// THE KEY THE CONTROL PLANE PROVISIONED (#1157), handed to the attacher as it was delivered.
	homes.mu.Lock()
	keys := slices.Clone(homes.keys)
	homes.mu.Unlock()

	delivered := aHomeDelivery().Home.Ceph
	if len(keys) != 1 || keys[0] == nil || keys[0].Entity != delivered.Entity ||
		keys[0].Key.Reveal() != delivered.Key.Reveal() || keys[0].FSID != delivered.FSID {
		t.Errorf("the attacher was handed %v, want the delivered key", keys)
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

	// ASKED AGAIN, NEVER REFUSED: a refused create is destroyed, and a cluster that did not
	// answer for a moment is no reason to end a new workspace. What the attach may have
	// given is let go of first.
	if !res.Workspace.NotAttempted || res.Workspace.NothingStarted || res.Workspace.Stopped {
		t.Errorf("a start whose home could not be attached answered %+v, want it not attempted", res.Workspace)
	}

	if _, detached := homes.seen(); len(detached) != 1 {
		t.Errorf("what the failed attach may have given was let go of %d times, want once", len(detached))
	}
}

// A FAILED START WHOSE VMM IS PROVED GONE LETS GO OF ITS HOME, since the plane then never
// sends it a destroy; and one whose home cannot be let go of is answered could-not-tell,
// never as one that started nothing, so the plane asks again.
func TestAFailedStartLetsGoOfItsHome(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		detachErr error
		nothing   bool
	}{
		"its home let go of":     {nil, true},
		"its home not let go of": {errors.New("the cluster did not answer"), false},
	} {
		homes := &recordingHomes{detachErr: c.detachErr}
		r, host := homesRunner(t, nil, homes)
		host.launchErr = errors.New("the restore was refused")

		cmd := aLaunch()
		cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
		if res.OK || res.Workspace.NothingStarted != c.nothing || res.Workspace.Stopped {
			t.Errorf("%s: a failed start answered %+v", name, res)
		}

		// THE GOLDEN IT WAS STARTED FROM IS NAMED, which a guest too old to mount a home
		// is built again from.
		if cmd.Snapshot == "" || !strings.Contains(res.Error, cmd.Snapshot) {
			t.Errorf("%s: a failed start does not name its golden's snapshot %q: %s", name, cmd.Snapshot, res.Error)
		}

		attached, detached := homes.seen()
		if len(attached) != 1 {
			t.Errorf("%s: attached %v", name, attached)
		}

		if want := c.detachErr == nil; (len(detached) == 1) != want {
			t.Errorf("%s: detached %v", name, detached)
		}

		if c.detachErr != nil && !strings.Contains(res.Error, "could not be told") {
			t.Errorf("%s: answered %q, want it to say the start's end could not be told", name, res.Error)
		}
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
	home := aNamedHome()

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
	if res.OK || res.Workspace.Stopped || !strings.Contains(res.Error, "detach") {
		t.Errorf("a destroy whose detach failed answered %+v, want an error the plane asks again on", res)
	}
}

// WHAT A COMPUTE WAS GIVEN IS LET GO OF BY THIS NODE'S RECORD, never by what a destroy
// happens to carry: a plane whose homes were turned off since sends none and the key is
// still revoked; a backend that moved, or this node no longer having one, is
// could-not-tell; and a home named to a node that never gave one is nothing to let go of.
func TestADestroyLetsGoOfWhatItsRecordNames(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("c", workspace.IDLength)
	name := provider.InstanceName(compute)
	req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}
	destroy := nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker}

	for label, c := range map[string]struct {
		recorded  bool
		where     string
		noBackend bool
		carries   bool
		ok        bool
		detached  []string
	}{
		"recorded, the destroy carries none":   {recorded: true, ok: true, detached: []string{compute + "/cephfs"}},
		"recorded, carried as another owner":   {recorded: true, carries: true, ok: true, detached: []string{compute + "/cephfs"}},
		"recorded, its backend moved since":    {recorded: true, where: "cephfs other/billet"},
		"recorded, no backend on this node":    {recorded: true, noBackend: true},
		"never recorded, carried, no backend":  {carries: true, noBackend: true, ok: true},
		"never recorded, carried, its backend": {carries: true, ok: true, detached: []string{compute + "/cephfs"}},
		"never recorded, none carried":         {ok: true},
	} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()

			records := filepath.Join(t.TempDir(), "homes")

			// THE RECORD AS THE NODE THAT ATTACHED WROTE IT, before the backend changed.
			if c.recorded {
				writer, _ := homesRunnerAt(t, nil, &recordingHomes{}, records)
				if err := writer.recordHome(compute, req, "cephfs homes/billet"); err != nil {
					t.Fatal(err)
				}
			}

			homes := &recordingHomes{where: c.where}
			if c.noBackend {
				homes = nil
			}

			r, _ := homesRunnerAt(t, map[string]*provider.Instance{name: {ID: name, Name: name, Running: true}}, homes,
				records)

			cmd := destroy
			if c.carries {
				// A HINT NAMING ANOTHER OWNER THAN THE RECORD: what is let go of is the record's.
				cmd.Home = &nodeapi.HomeDelivery{Backend: config.HomesCephFS,
					Owner: nodeapi.HomeOwner{Org: 42, User: 7}}
				if c.recorded {
					cmd.Home.Owner = nodeapi.HomeOwner{Org: 43, User: 8}
				}
			}

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy, cmd, false)
			if res.OK != c.ok {
				t.Fatalf("the destroy answered %+v, want OK %v", res, c.ok)
			}

			if homes != nil {
				if _, detached := homes.seen(); !slices.Equal(detached, c.detached) {
					t.Errorf("detached %v, want %v", detached, c.detached)
				}

				homes.mu.Lock()
				owners := slices.Clone(homes.owners)
				homes.mu.Unlock()

				for _, o := range owners {
					if o != req.Owner {
						t.Errorf("detached the home of %+v, want %+v's, the owner it was given to", o, req.Owner)
					}
				}
			}

			_, found, err := r.readHomeRecord(compute)
			if err != nil {
				t.Fatal(err)
			}

			if want := c.recorded && !c.ok; found != want {
				t.Errorf("the record is there: %v, want %v (kept only while what it names is not let go of)", found, want)
			}
		})
	}
}

// A START RECORDS ITS HOME BEFORE ANYTHING IS ATTACHED, so what the attach gave is let go
// of whatever comes after.
func TestAStartRecordsItsHomeBeforeAttaching(t *testing.T) {
	t.Parallel()

	homes := &recordingHomes{attachErr: errors.New("the cluster did not answer"),
		detachErr: errors.New("nor here")}
	r, _ := homesRunner(t, nil, homes)

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}

	_ = r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)

	rec, found, err := r.readHomeRecord(cmd.Compute)
	if err != nil || !found {
		t.Fatalf("a start whose attach failed and was not let go of left no record (%v): its key could be lost", err)
	}

	if rec.Org != 42 || rec.User != 7 || rec.Backend != config.HomesCephFS || rec.Where != "cephfs homes/billet" ||
		rec.Compute != cmd.Compute {
		t.Errorf("the record is %+v", rec)
	}

	homes.mu.Lock()
	unrecorded := slices.Clone(homes.unrecorded)
	homes.mu.Unlock()

	if len(unrecorded) != 0 {
		t.Errorf("the attacher was asked for %v before the node had recorded it", unrecorded)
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
		nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker, Home: aNamedHome()}, false)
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
		// A DELIVER RENEWS ONLY A HOME WHOSE CREDENTIAL LAPSES: a cephfs home's key does not.
		"a cephfs home on a deliver": {nodeapi.CommandWorkspaceDeliver, func(c *nodeapi.WorkspaceCommand) {
			c.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}
		}, "never lapses"},
		"a destroy's home on a launch": {nodeapi.CommandWorkspaceLaunch, func(c *nodeapi.WorkspaceCommand) {
			c.Home = aNamedHome()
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
		"a resume naming no conversation": {nodeapi.CommandWorkspaceLaunch, func(c *nodeapi.WorkspaceCommand) {
			c.Name, c.AgentResume = "feature-x", true
		}, "does not name"},
		"a resume on a destroy": {nodeapi.CommandWorkspaceDestroy, func(c *nodeapi.WorkspaceCommand) {
			c.AgentResume = true
		}, "only a workspace's start"},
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

// A START THAT FAILS WHILE ITS VMM MAY STILL RUN KEEPS ITS HOME: an instance found is what
// an earlier attempt started, its guest may hold the mount, and its destroy lets go of it.
func TestAFailedStartWhoseVMMMayRunKeepsItsHome(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}
	name := provider.InstanceName(cmd.Compute)

	homes := &recordingHomes{}
	r, host := homesRunner(t, map[string]*provider.Instance{name: {ID: name, Name: name, Running: true}}, homes)
	host.launchErr = errors.New("the checkout could not be attached")

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if res.OK || res.Workspace.NothingStarted || res.Workspace.Stopped {
		t.Fatalf("a failed start with its VMM there answered %+v", res)
	}

	if _, detached := homes.seen(); len(detached) != 0 {
		t.Errorf("a home was let go of under a VMM that may still run: %v", detached)
	}

	if _, found, err := r.readHomeRecord(cmd.Compute); err != nil || !found {
		t.Errorf("the record of a home a running VMM may hold is gone (%v)", err)
	}
}

// A FAILED START WITH NO HOME ON ITS COMMAND STILL LETS GO OF AN EARLIER ATTEMPT'S: the
// record decides, so homes turned off between two attempts leave no key behind.
func TestAFailedStartLetsGoOfAnEarlierAttemptsHome(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	homes := &recordingHomes{}
	r, host := homesRunner(t, nil, homes)

	req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}
	if err := r.recordHome(cmd.Compute, req, "cephfs homes/billet"); err != nil {
		t.Fatal(err)
	}

	host.launchErr = errors.New("the restore was refused")

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if res.OK || !res.Workspace.NothingStarted {
		t.Fatalf("a failed start answered %+v", res)
	}

	if _, detached := homes.seen(); !slices.Equal(detached, []string{cmd.Compute + "/cephfs"}) {
		t.Errorf("an earlier attempt's home was let go of %v", detached)
	}

	if _, found, err := r.readHomeRecord(cmd.Compute); err != nil || found {
		t.Errorf("the record outlived the release (%v)", err)
	}
}

// A RESUME WHOSE HOME CANNOT BE ATTACHED IS ASKED AGAIN, never refused: a refused resume
// sends its workspace to recovery.
func TestAResumeWhoseHomeCannotBeAttachedIsAskedAgain(t *testing.T) {
	t.Parallel()

	cmd := withGenerationKey(aLaunch())
	cmd.GenerationEvidence = &nodeapi.GenerationEvidence{}
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}

	homes := &recordingHomes{attachErr: errors.New("the cluster did not answer")}
	records := filepath.Join(t.TempDir(), "homes")
	homes.records = records

	host := &suspendingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{kind: config.ProviderFirecracker,
		live: map[string]*provider.Instance{}}}}
	a, node := newAllocatorWithHost(t)
	r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil,
		WithHomes(map[string]HomeAttacher{config.HomesCephFS: homes}, records),
		WithGenerationSealers(fakeGenerationSealers))

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceResume, cmd, false)
	if res.OK || !res.Workspace.NotAttempted || !strings.Contains(res.Error, "attach the owner's home") {
		t.Errorf("a resume whose home could not be attached answered %+v (%s), want not attempted", res.Workspace,
			res.Error)
	}

	if host.resumed != 0 {
		t.Error("the backend was asked to resume without the home")
	}
}

// A COMPUTE WHOSE VMM MAY RUN, ALREADY GIVEN ONE HOME, IS GIVEN NO OTHER: its record is
// kept and the start is could-not-tell, since writing over it would forget what the first
// gave. (With no VMM, the first is let go of and the start asked again.)
func TestAComputeGivenAHomeIsGivenNoOther(t *testing.T) {
	t.Parallel()

	for label, c := range map[string]struct {
		org   int64
		where string
		ok    bool
	}{
		"the same home again":         {org: 42, where: "cephfs homes/billet", ok: true},
		"another owner's":             {org: 43, where: "cephfs homes/billet"},
		"the same owner's, elsewhere": {org: 42, where: "cephfs other/billet"},
	} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()

			cmd := aLaunch()
			cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}

			name := provider.InstanceName(cmd.Compute)
			homes := &recordingHomes{}
			r, _ := homesRunner(t, map[string]*provider.Instance{name: {ID: name, Name: name, Running: true}}, homes)

			first := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: c.org, User: 7}}
			if err := r.recordHome(cmd.Compute, first, c.where); err != nil {
				t.Fatal(err)
			}

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)

			if attached, _ := homes.seen(); (len(attached) == 1) != c.ok {
				t.Errorf("attached %v, want attached %v (%+v)", attached, c.ok, res)
			}

			if c.ok {
				return
			}

			rec, found, err := r.readHomeRecord(cmd.Compute)
			if err != nil || !found || rec.Org != c.org || rec.Where != c.where {
				t.Errorf("the first home's record became %+v, %v, %v", rec, found, err)
			}

			if res.OK || !strings.Contains(res.Error, "is let go of before another is given") {
				t.Errorf("a start asking another home of a compute given one answered %+v", res)
			}
		})
	}
}

// A STORE WHOSE IDENTITY CANNOT BE READ GIVES NOTHING: where its homes are is what every
// record is checked against.
func TestAStoreThatCannotSayWhereItIsGivesNothing(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}

	homes := &recordingHomes{whereErr: errors.New("the monitors did not answer")}
	r, _ := homesRunner(t, nil, homes)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if res.OK || !strings.Contains(res.Error, "could not be told") {
		t.Errorf("a start whose store could not say where it is answered %+v", res)
	}

	if attached, _ := homes.seen(); len(attached) != 0 {
		t.Errorf("a home was given by a store that could not say where it is: %v", attached)
	}
}

// A HOME WHOSE VMM ENDED WITHOUT A DESTROY IS LET GO OF BY THE SWEEP, once the ledger no
// longer charges its compute here and the provider's whole list does not name it; one
// still charged, or still listed, is kept, and a ledger that cannot answer lets go of none.
func TestTheSweepLetsGoOfAHomeNoComputeHolds(t *testing.T) {
	t.Parallel()

	gone, listed, charged := strings.Repeat("d", workspace.IDLength), strings.Repeat("e", workspace.IDLength),
		strings.Repeat("f", workspace.IDLength)
	name := provider.InstanceName(listed)
	instances := []*provider.Instance{{ID: name, Name: name}}

	homes := &recordingHomes{}
	r, _ := homesRunner(t, nil, homes)

	req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}
	for _, compute := range []string{gone, listed, charged} {
		if err := r.recordHome(compute, req, "cephfs homes/billet"); err != nil {
			t.Fatal(err)
		}
	}

	ledger, ok := r.alloc.(workspaceLedger)
	if !ok {
		t.Fatalf("the runner's ledger is %T", r.alloc)
	}

	r.alloc = workspaceLedger{Allocator: ledger.Allocator, err: errors.New("the ledger did not answer")}
	r.releaseUnchargedHomes(t.Context(), instances)

	if _, detached := homes.seen(); len(detached) != 0 {
		t.Fatalf("a sweep that could not read the ledger let go of %v", detached)
	}

	r.alloc = workspaceLedger{Allocator: ledger.Allocator, open: map[string]workspace.Kind{charged: workspace.KindWorkspace}}
	r.releaseUnchargedHomes(t.Context(), instances)

	if _, detached := homes.seen(); !slices.Equal(detached, []string{gone + "/cephfs"}) {
		t.Errorf("the sweep let go of %v, want only the home no compute holds", detached)
	}

	for compute, want := range map[string]bool{gone: false, listed: true, charged: true} {
		if _, found, err := r.readHomeRecord(compute); err != nil || found != want {
			t.Errorf("%s's record is there: %v (%v), want %v", compute, found, err, want)
		}
	}
}

// A RECORD IS READ ONLY AS THIS NODE WROTE IT: one value, of known fields, naming the
// compute its file is named for. Anything else is could-not-tell, never "no record".
func TestARecordIsReadOnlyAsTheNodeWroteIt(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("c", workspace.IDLength)
	good := `{"compute":"` + compute + `","node":"test-host","backend":"cephfs","org":42,"user":7,"where":"w"}`

	for label, c := range map[string]struct {
		body string
		ok   bool
	}{
		"as written":            {good, true},
		"another compute's":     {strings.Replace(good, compute, strings.Repeat("d", workspace.IDLength), 1), false},
		"two values":            {good + good, false},
		"an unknown field":      {strings.Replace(good, `"where"`, `"key":"x","where"`, 1), false},
		"an owner that is none": {strings.Replace(good, `"org":42`, `"org":0`, 1), false},
	} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()

			r, _ := homesRunner(t, nil, &recordingHomes{})
			if err := r.holdHomeRecords(); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(r.homeRecords, compute+".json"), []byte(c.body), 0o600); err != nil {
				t.Fatal(err)
			}

			_, found, err := r.readHomeRecord(compute)
			if c.ok != (found && err == nil) || (!c.ok && err == nil) {
				t.Errorf("read found %v, %v; want read %v, and could-not-tell otherwise", found, err, c.ok)
			}
		})
	}
}

// A RECORDS DIRECTORY THAT IS A LINK IS COULD-NOT-TELL on every path, never an empty one:
// a destroy is not answered stopped, and no start is given a home through it.
func TestALinkedRecordsDirectoryIsCouldNotTell(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	target, records := filepath.Join(dir, "elsewhere"), filepath.Join(dir, "homes")
	mustMkdirNode(t, target)

	if err := os.Symlink(target, records); err != nil {
		t.Fatal(err)
	}

	compute := strings.Repeat("b", workspace.IDLength)
	name := provider.InstanceName(compute)
	homes := &recordingHomes{}
	r, _ := homesRunnerAt(t, map[string]*provider.Instance{name: {ID: name, Name: name, Running: true}}, homes, records)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
		nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker}, false)
	if res.OK || res.Workspace.Stopped {
		t.Errorf("a destroy over a linked records directory answered %+v", res)
	}

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false); res.OK {
		t.Errorf("a start over a linked records directory answered %+v", res)
	}

	if attached, _ := homes.seen(); len(attached) != 0 {
		t.Errorf("a home was given through a linked records directory: %v", attached)
	}
}

func mustMkdirNode(t *testing.T, dir string) {
	t.Helper()

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}

// THE SWEEP ITSELF LETS GO OF THE HOMES NO COMPUTE HOLDS, and only this node's: a record
// another node wrote, copied here, names a compute this node never held.
func TestASweepLetsGoOfOnlyItsOwnUnheldHomes(t *testing.T) {
	t.Parallel()

	mine, theirs := strings.Repeat("d", workspace.IDLength), strings.Repeat("e", workspace.IDLength)

	homes := &recordingHomes{}
	r, _ := homesRunner(t, nil, homes)

	req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}
	if err := r.recordHome(mine, req, "cephfs homes/billet"); err != nil {
		t.Fatal(err)
	}

	foreign := `{"compute":"` + theirs + `","node":"other-host","backend":"cephfs","org":42,"user":7,` +
		`"where":"cephfs homes/billet"}`
	if err := os.WriteFile(filepath.Join(r.homeRecords, theirs+".json"), []byte(foreign), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if _, detached := homes.seen(); !slices.Equal(detached, []string{mine + "/cephfs"}) {
		t.Errorf("the sweep let go of %v, want only this node's home no compute holds", detached)
	}
}

// A DESTROY'S MALFORMED HOME IS NO REASON TO KEEP A KEY: the record decides.
func TestADestroysMalformedHomeLeavesTheRecordToDecide(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("c", workspace.IDLength)
	homes := &recordingHomes{}
	r, _ := homesRunner(t, nil, homes)

	req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}
	if err := r.recordHome(compute, req, "cephfs homes/billet"); err != nil {
		t.Fatal(err)
	}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy, nodeapi.WorkspaceCommand{Compute: compute,
		Provider: config.ProviderFirecracker, Home: &nodeapi.HomeDelivery{Backend: "nfs"}}, false)
	if !res.OK || !res.Workspace.Stopped {
		t.Fatalf("a destroy with a malformed home answered %+v", res)
	}

	if _, detached := homes.seen(); !slices.Equal(detached, []string{compute + "/cephfs"}) {
		t.Errorf("detached %v, want the record's home", detached)
	}
}

// A SWEEP PASSES OVER A RECORD IT CANNOT LET GO OF, never the ones after it; and a store
// that cannot say where it is ends the pass, asked once, not once a record.
func TestASweepIsHeldBackByNoOneRecord(t *testing.T) {
	t.Parallel()

	stuck, next := strings.Repeat("d", workspace.IDLength), strings.Repeat("e", workspace.IDLength)
	req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}

	homes := &recordingHomes{failDetach: map[string]bool{stuck: true}}
	r, _ := homesRunner(t, nil, homes)

	for _, compute := range []string{stuck, next} {
		if err := r.recordHome(compute, req, "cephfs homes/billet"); err != nil {
			t.Fatal(err)
		}
	}

	r.releaseUnchargedHomes(t.Context(), nil)

	if _, detached := homes.seen(); !slices.Equal(detached, []string{next + "/cephfs"}) {
		t.Errorf("the sweep let go of %v, want the record after the stuck one", detached)
	}

	if _, found, err := r.readHomeRecord(stuck); err != nil || !found {
		t.Errorf("the stuck record is gone (%v)", err)
	}

	unknown := &recordingHomes{}
	r2, _ := homesRunner(t, nil, unknown)

	for _, compute := range []string{stuck, next} {
		if err := r2.recordHome(compute, req, "cephfs homes/billet"); err != nil {
			t.Fatal(err)
		}
	}

	unknown.mu.Lock()
	unknown.whereErr, unknown.wheres = errors.New("the monitors did not answer"), 0
	unknown.mu.Unlock()

	r2.releaseUnchargedHomes(t.Context(), nil)

	unknown.mu.Lock()
	wheres := unknown.wheres
	unknown.mu.Unlock()

	if wheres != 1 {
		t.Errorf("a store that cannot say where it is was asked %d times in one pass, want once", wheres)
	}
}

// A STORE THAT MOVED WHILE A KEY WAS REVOKED KEEPS THE RECORD: the revoke proved the key's
// absence somewhere it may never have been.
func TestARecordIsKeptWhenItsStoreMovedDuringTheRevoke(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("c", workspace.IDLength)
	homes := &recordingHomes{whereAfterDetach: "cephfs elsewhere/billet"}
	r, _ := homesRunner(t, nil, homes)

	req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}
	if err := r.recordHome(compute, req, "cephfs homes/billet"); err != nil {
		t.Fatal(err)
	}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
		nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker}, false)
	if res.OK || res.Workspace.Stopped {
		t.Errorf("a destroy whose store moved during the revoke answered %+v", res)
	}

	if _, found, err := r.readHomeRecord(compute); err != nil || !found {
		t.Errorf("the record of a revoke proved elsewhere is gone (%v)", err)
	}
}

// A FAILED START OF A COMPUTE THAT IS NOT ONE KEEPS ITS PROOF: nothing was recorded for it,
// so nothing is asked, and the answer that nothing started stands.
func TestAFailedStartOfNoComputeKeepsItsAnswer(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	cmd.Compute = "../not-a-compute"

	r, _ := homesRunner(t, nil, &recordingHomes{})

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if res.OK || !res.Workspace.NothingStarted {
		t.Errorf("a start of a compute that is not one answered %+v", res)
	}
}

// A DESTROY ON THIS NODE OF A COMPUTE WHOSE RECORD ANOTHER NODE WROTE LETS GO OF NOTHING:
// this node's proof of its own VMM says nothing of the one the writer gave a key to.
func TestADestroyLeavesAnotherNodesRecord(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("c", workspace.IDLength)
	homes := &recordingHomes{}
	r, _ := homesRunner(t, nil, homes)

	if err := r.holdHomeRecords(); err != nil {
		t.Fatal(err)
	}

	foreign := `{"compute":"` + compute + `","node":"other-host","backend":"cephfs","org":42,"user":7,` +
		`"where":"cephfs homes/billet"}`
	if err := os.WriteFile(filepath.Join(r.homeRecords, compute+".json"), []byte(foreign), 0o600); err != nil {
		t.Fatal(err)
	}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
		nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker}, false)
	if res.OK || res.Workspace.Stopped || !strings.Contains(res.Error, "other-host") {
		t.Errorf("a destroy over another node's record answered %+v", res)
	}

	if _, detached := homes.seen(); len(detached) != 0 {
		t.Errorf("another node's home was let go of: %v", detached)
	}
}

// A RECORD, OR ITS DIRECTORY, ANOTHER ACCOUNT COULD WRITE IS COULD-NOT-TELL: it could name
// another owner, and prove that one's key absent in place of the real one.
func TestARecordOthersCouldWriteIsCouldNotTell(t *testing.T) {
	t.Parallel()

	for label, loosen := range map[string]func(r *Runner, record string) error{
		"a record others write":     func(_ *Runner, record string) error { return os.Chmod(record, 0o666) },
		"a record its group writes": func(_ *Runner, record string) error { return os.Chmod(record, 0o620) },
		"a directory others write":  func(r *Runner, _ string) error { return os.Chmod(r.homeRecords, 0o777) },
	} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()

			compute := strings.Repeat("c", workspace.IDLength)
			homes := &recordingHomes{}
			r, _ := homesRunner(t, nil, homes)

			req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}
			if err := r.recordHome(compute, req, "cephfs homes/billet"); err != nil {
				t.Fatal(err)
			}

			if err := loosen(r, filepath.Join(r.homeRecords, compute+".json")); err != nil {
				t.Fatal(err)
			}

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
				nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker}, false)
			if res.OK || res.Workspace.Stopped {
				t.Errorf("a destroy over %s answered %+v", label, res)
			}

			if _, detached := homes.seen(); len(detached) != 0 {
				t.Errorf("%s was let go of: %v", label, detached)
			}
		})
	}
}

// A HOME GIVEN WHILE ITS STORE MOVED IS NOT DELIVERED, and its record is kept for whatever
// was given.
func TestAHomeGivenWhileItsStoreMovedIsNotDelivered(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}

	homes := &recordingHomes{whereAfterAttach: "cephfs elsewhere/billet"}
	r, host := homesRunner(t, nil, homes)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if res.OK || !strings.Contains(res.Error, "changed or could not be told while it was given") {
		t.Errorf("a start whose store moved while its home was given answered %+v", res)
	}

	if len(host.specs()) != 0 {
		t.Error("a home given while its store moved was delivered")
	}

	if _, found, err := r.readHomeRecord(cmd.Compute); err != nil || !found {
		t.Errorf("the record of what was given is gone (%v)", err)
	}
}

// A SWEEP STOPS AFTER A FEW FAILED RELEASES: a store whose monitors answer and whose
// volumes module does not would otherwise cost the node's loop a timeout a record.
func TestASweepStopsAfterAFewFailedReleases(t *testing.T) {
	t.Parallel()

	homes := &recordingHomes{failDetach: map[string]bool{}}
	r, _ := homesRunner(t, nil, homes)

	req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}
	for _, c := range "abcdef" {
		compute := strings.Repeat(string(c), workspace.IDLength)
		homes.failDetach[compute] = true

		if err := r.recordHome(compute, req, "cephfs homes/billet"); err != nil {
			t.Fatal(err)
		}
	}

	r.releaseUnchargedHomes(t.Context(), nil)

	homes.mu.Lock()
	attempts := homes.attempts
	homes.mu.Unlock()

	if attempts != releaseSweepFailures {
		t.Errorf("a sweep asked %d failing releases, want %d before it stopped", attempts, releaseSweepFailures)
	}
}

// HOMES HELD FOR AN OPERATOR STOP NO SWEEP: they are passed over without being asked and
// without counting as failures, so a sweep that meets more of them than its failure budget
// still lets go of the home after them.
func TestASweepPassesOverHomesHeldForAnOperator(t *testing.T) {
	t.Parallel()

	// EIGHT HELD AND ONE FREE, ONE SWEEP EACH TIME: a sweep that counted the held as failures
	// would stop after three of them, so it would reach the free one first in about one
	// order in three, and five times running only by chance well under one in a hundred.
	for range 5 {
		homes := &recordingHomes{}
		r, _ := homesRunner(t, nil, homes)

		req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}
		for _, c := range "abcd0123" {
			compute := strings.Repeat(string(c), workspace.IDLength)
			if err := r.markHomeGiven(homeRecord{Compute: compute, Node: r.node, Backend: req.Backend, Org: 42,
				User: 7, Where: "cephfs homes/billet", Given: "cephfs other-cluster homes/billet"}); err != nil {
				t.Fatal(err)
			}
		}

		free := strings.Repeat("e", workspace.IDLength)
		if err := r.recordHome(free, req, "cephfs homes/billet"); err != nil {
			t.Fatal(err)
		}

		r.releaseUnchargedHomes(t.Context(), nil)

		homes.mu.Lock()
		attempts := homes.attempts
		homes.mu.Unlock()

		if _, detached := homes.seen(); !slices.Equal(detached, []string{free + "/cephfs"}) || attempts != 1 {
			t.Fatalf("a sweep let go of %v in %d asks, want only the free home, once", detached, attempts)
		}
	}
}

// A HOME THE ATTACH SAYS IT GAVE ELSEWHERE THAN THE RECORD IS NOT DELIVERED, even where the
// store's answer after says the record's place: a configuration that moved and moved back
// would otherwise hide a key given on another cluster.
func TestAHomeGivenElsewhereThanItsRecordIsNotDelivered(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}

	homes := &recordingHomes{givenWhere: "cephfs other-cluster homes/billet"}
	r, host := homesRunner(t, nil, homes)

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if res.OK || !strings.Contains(res.Error, "was given at cephfs other-cluster") {
		t.Errorf("a start whose home was given elsewhere answered %+v", res)
	}

	if len(host.specs()) != 0 {
		t.Error("a home given elsewhere than its record was delivered")
	}

	// NOTHING LET GO OF BY THE RECORD, which names a place the key may not be, and the
	// start could-not-tell, so neither the plane nor this node takes the key for gone.
	if _, detached := homes.seen(); len(detached) != 0 {
		t.Errorf("a home given elsewhere was let go of by its record: %v", detached)
	}

	if _, found, err := r.readHomeRecord(cmd.Compute); err != nil || !found {
		t.Errorf("the record of a home given elsewhere is gone (%v)", err)
	}

	if res.Workspace.NothingStarted || res.Workspace.Stopped || res.Workspace.NotAttempted {
		t.Errorf("a home given elsewhere answered %+v, want could-not-tell", res.Workspace)
	}

	// AND NO LATER DESTROY, BY THIS PROCESS OR THE NEXT, LETS GO OF IT: the record says where
	// it was given, and a revoke proved where the record first said would prove nothing.
	next, _ := homesRunnerAt(t, nil, homes, r.homeRecords)

	for _, runner := range []*Runner{r, next} {
		res := runner.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
			nodeapi.WorkspaceCommand{Compute: cmd.Compute, Provider: config.ProviderFirecracker}, false)
		if res.Workspace.Stopped || !strings.Contains(res.Error, "an operator revokes it") {
			t.Errorf("a destroy of a home given elsewhere answered %+v (%s)", res.Workspace, res.Error)
		}
	}

	if _, detached := homes.seen(); len(detached) != 0 {
		t.Errorf("a destroy let go of a home given elsewhere by its record: %v", detached)
	}

	if rec, found, err := next.readHomeRecord(cmd.Compute); err != nil || !found ||
		rec.Given != "cephfs other-cluster homes/billet" {
		t.Errorf("the record of a home given elsewhere is %+v, %v (%v)", rec, found, err)
	}
}

// A RECORDS DIRECTORY OTHERS COULD WRITE IS REFUSED BY A START, NEVER MENDED: a mode
// changed now cannot prove no record was lost while it could be written.
func TestAStartRefusesARecordsDirectoryOthersCouldWrite(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}

	homes := &recordingHomes{}
	r, _ := homesRunner(t, nil, homes)

	if err := r.holdHomeRecords(); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(r.homeRecords, 0o777); err != nil {
		t.Fatal(err)
	}

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false); res.OK {
		t.Errorf("a start over a records directory others could write answered %+v", res)
	}

	if attached, _ := homes.seen(); len(attached) != 0 {
		t.Errorf("a home was given over a records directory others could write: %v", attached)
	}

	if st, err := os.Stat(r.homeRecords); err != nil || st.Mode().Perm() != 0o777 {
		t.Errorf("the directory's mode was mended to %v (%v)", st.Mode().Perm(), err)
	}
}

// A DESTROY'S HOME IS ASKED OF THE STORE WHENEVER THERE IS NO RECORD, in a directory there
// or none: a directory there now may have been made again since the key was given, so no
// record in it proves nothing.
func TestADestroysHintIsAskedWithNoRecord(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		made bool
		want int
	}{
		"a directory with no record": {made: true, want: 1},
		"no directory at all":        {made: false, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			records := filepath.Join(t.TempDir(), "homes")
			if c.made {
				if err := os.Mkdir(records, 0o700); err != nil {
					t.Fatal(err)
				}
			}

			homes := &recordingHomes{}
			r, _ := homesRunnerAt(t, nil, homes, records)
			compute := strings.Repeat("c", workspace.IDLength)

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
				nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker,
					Home: aNamedHome()}, false)
			if !res.OK || !res.Workspace.Stopped {
				t.Fatalf("a destroy of a VMM already gone answered %+v (%s)", res.Workspace, res.Error)
			}

			if _, detached := homes.seen(); len(detached) != c.want {
				t.Errorf("the destroy let go of %v, want %d", detached, c.want)
			}
		})
	}
}

// A HOME GIVEN ELSEWHERE WHOSE RECORD COULD NOT BE WRITTEN SO IS HELD ALL THE SAME: a start
// asked again, finding the store back where the record says, gives nothing and delivers
// nothing, its record is written so then, and no destroy lets it go.
func TestAHomeGivenElsewhereIsHeldThoughItsRecordCouldNotSaySo(t *testing.T) {
	t.Parallel()

	cmd := aLaunch()
	cmd.Deliveries = nodeapi.WorkspaceDeliveries{aHomeDelivery()}

	homes := &recordingHomes{givenWhere: "cephfs other-cluster homes/billet"}
	r, host := homesRunner(t, nil, homes)

	// THE RECORD'S PLACE TAKEN BY A DIRECTORY as the home is given, so no record can be
	// read or written there, until the end of the test: only the process's hold refuses.
	blocked := filepath.Join(r.homeRecords, cmd.Compute+".json")
	homes.onAttach = func(string) {
		if err := os.Remove(blocked); err != nil {
			t.Error(err)
		}

		if err := os.Mkdir(blocked, 0o700); err != nil {
			t.Error(err)
		}
	}

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false); res.OK ||
		!strings.Contains(res.Error, "was given at cephfs other-cluster") {
		t.Fatalf("a start whose home was given elsewhere answered %+v (%s)", res.Workspace, res.Error)
	}

	homes.mu.Lock()
	homes.givenWhere, homes.onAttach = "", nil
	homes.mu.Unlock()

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, cmd, false)
	if res.OK || !strings.Contains(res.Error, "held for an operator") {
		t.Errorf("the start asked again answered %+v (%s)", res.Workspace, res.Error)
	}

	if attached, _ := homes.seen(); len(attached) != 1 || len(host.specs()) != 0 {
		t.Errorf("a home held for an operator was given again (%v) or delivered (%d)", attached, len(host.specs()))
	}

	res = r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
		nodeapi.WorkspaceCommand{Compute: cmd.Compute, Provider: config.ProviderFirecracker,
			Home: aNamedHome()}, false)
	if res.Workspace.Stopped || !strings.Contains(res.Error, "an operator revokes it") {
		t.Errorf("a destroy of the held home answered %+v (%s)", res.Workspace, res.Error)
	}

	homes.mu.Lock()
	attempts := homes.attempts
	homes.mu.Unlock()

	if _, detached := homes.seen(); len(detached) != 0 || attempts != 0 {
		t.Errorf("a destroy let go of the held home: %v, %d asked", detached, attempts)
	}

	// ONCE THE PLACE IS FREE, the next sweep writes the record so, with no command about
	// the compute to carry it, and whatever the backend's list answers.
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}

	host.listErr = errors.New("the list failed")

	if err := r.Sweep(t.Context()); err == nil {
		t.Error("a sweep whose list failed answered nil")
	}

	host.listErr = nil

	if rec, found, err := r.readHomeRecord(cmd.Compute); err != nil || !found || rec.Given != "cephfs other-cluster homes/billet" {
		t.Errorf("the held home's record is %+v, %v (%v)", rec, found, err)
	}

	// NOR DOES A START WITHOUT A HOME go on, in this process or the next, which knows the
	// hold by its record alone: homes turned off since change nothing about the key.
	bare := cmd
	bare.Deliveries = nil

	next, nextHost := homesRunnerAt(t, nil, homes, r.homeRecords)

	// EVERY KIND OF START, ON A DRAINING NODE TOO, whose absence check would otherwise answer
	// first that nothing started.
	for name, c := range map[string]struct {
		runner   *Runner
		host     *launchingHost
		kind     nodeapi.CommandKind
		draining bool
	}{
		"this process":            {r, host, nodeapi.CommandWorkspaceLaunch, false},
		"the next":                {next, nextHost, nodeapi.CommandWorkspaceLaunch, false},
		"a fork":                  {r, host, nodeapi.CommandWorkspaceFork, false},
		"a resume":                {r, host, nodeapi.CommandWorkspaceResume, false},
		"a launch while draining": {next, nextHost, nodeapi.CommandWorkspaceLaunch, true},
	} {
		res := c.runner.WorkspaceCommand(t.Context(), c.kind, bare, c.draining)
		if res.OK || !strings.Contains(res.Error, "held for an operator") || res.Workspace.NothingStarted ||
			res.Workspace.NotAttempted || res.Workspace.Stopped {
			t.Errorf("%s: a start without a home of a held compute answered %+v (%s)", name, res.Workspace, res.Error)
		}

		if n := len(c.host.specs()); n != 0 {
			t.Errorf("%s: a held compute was launched %d times", name, n)
		}
	}

	// THE NEXT PROCESS, HAVING READ THE HOLD, KEEPS IT when its record is lost: a start, a
	// destroy and a sweep still refuse, and the sweep writes the record again.
	if err := os.Remove(filepath.Join(r.homeRecords, cmd.Compute+".json")); err != nil {
		t.Fatal(err)
	}

	if res := next.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, bare, false); res.OK ||
		!strings.Contains(res.Error, "held for an operator") {
		t.Errorf("a start after the held record was lost answered %+v (%s)", res.Workspace, res.Error)
	}

	if res := next.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
		nodeapi.WorkspaceCommand{Compute: cmd.Compute, Provider: config.ProviderFirecracker}, false); res.Workspace.Stopped {
		t.Errorf("a destroy after the held record was lost answered %+v (%s)", res.Workspace, res.Error)
	}

	nextHost.listErr = errors.New("the list failed")

	if err := next.Sweep(t.Context()); err == nil {
		t.Error("a sweep whose list failed answered nil")
	}

	if rec, found, err := next.readHomeRecord(cmd.Compute); err != nil || !found ||
		rec.Given != "cephfs other-cluster homes/billet" {
		t.Errorf("the lost held record was written again as %+v, %v (%v)", rec, found, err)
	}

	if _, detached := homes.seen(); len(detached) != 0 {
		t.Errorf("a held home was let go of after its record was lost: %v", detached)
	}
}

// A RESTARTED NODE HOLDS EVERY MARKED RECORD ITS FIRST SWEEP FINDS, its own and another
// node's, whatever the backend's list answers: once the files are lost, neither compute
// starts and its own is let go of by no destroy, and the refusal names the node that wrote
// each. A repair writes over no record but the one it holds.
func TestARestartedNodeHoldsEveryMarkedRecord(t *testing.T) {
	t.Parallel()

	homes := &recordingHomes{}
	r, _ := homesRunner(t, nil, homes)

	own := strings.Repeat("a", workspace.IDLength)
	foreign := strings.Repeat("b", workspace.IDLength)

	for compute, node := range map[string]string{own: r.node, foreign: "other-node"} {
		if err := r.markHomeGiven(homeRecord{Compute: compute, Node: node, Backend: config.HomesCephFS, Org: 42,
			User: 7, Where: "cephfs homes/billet", Given: "cephfs other-cluster homes/billet"}); err != nil {
			t.Fatal(err)
		}
	}

	next, nextHost := homesRunnerAt(t, nil, homes, r.homeRecords)
	nextHost.listErr = errors.New("the list failed")

	if err := next.Sweep(t.Context()); err == nil {
		t.Error("a sweep whose list failed answered nil")
	}

	for _, compute := range []string{own, foreign} {
		if err := os.Remove(filepath.Join(r.homeRecords, compute+".json")); err != nil {
			t.Fatal(err)
		}
	}

	for compute, node := range map[string]string{own: next.node, foreign: "other-node"} {
		bare := aLaunch()
		bare.Compute = compute

		res := next.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceLaunch, bare, false)
		if res.OK || !strings.Contains(res.Error, "held for an operator") || !strings.Contains(res.Error, "node "+node) {
			t.Errorf("a start of %s after its marked record was lost answered %+v (%s)", compute, res.Workspace,
				res.Error)
		}
	}

	if err := os.Remove(filepath.Join(r.homeRecords, own+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	res := next.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
		nodeapi.WorkspaceCommand{Compute: own, Provider: config.ProviderFirecracker, Home: aNamedHome()}, false)
	if res.Workspace.Stopped || !strings.Contains(res.Error, "held for an operator") {
		t.Errorf("a destroy of a held compute whose record was lost answered %+v (%s)", res.Workspace, res.Error)
	}

	if _, detached := homes.seen(); len(detached) != 0 {
		t.Errorf("a held home was let go of: %v", detached)
	}

	// A REPAIR WRITES OVER NO OTHER RECORD: one marking another place is left as it is, and
	// both are held.
	other := homeRecord{Compute: own, Node: next.node, Backend: config.HomesCephFS, Org: 42, User: 7,
		Where: "cephfs homes/billet", Given: "cephfs a-third-cluster homes/billet"}
	if err := os.Remove(filepath.Join(r.homeRecords, own+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	if err := r.markHomeGiven(other); err != nil {
		t.Fatal(err)
	}

	held, _ := next.heldElsewhere(own)
	if err := next.markHomeGiven(held); err == nil || !strings.Contains(err.Error(), "both are held") {
		t.Errorf("a repair over another mark answered %v, want refused", err)
	}

	if rec, found, err := next.readHomeRecord(own); err != nil || !found || rec != other {
		t.Errorf("the other mark became %+v, %v (%v)", rec, found, err)
	}
}

// A RECORD OF A KEY THE CONTROL PLANE REVOKES IS LET GO OF WITH NO BACKEND CONFIGURED
// (#1157): its guest held the only copy, so a node whose node.ceph.homes was removed never
// strands its compute's destroy; a record a node wrote when it provisioned its own, naming a
// cluster, is still could-not-tell.
func TestARecordOfAKeyTheControlPlaneRevokesNeedsNoBackend(t *testing.T) {
	t.Parallel()

	req := agentauth.HomeRequest{Backend: config.HomesCephFS, Owner: agentauth.Owner{Org: 42, User: 7}}

	for _, tc := range []struct {
		name, where string
		released    bool
	}{
		{"given by the control plane", HomeGivenByControlPlane, true},
		{"provisioned by a node, naming a cluster", "cephfs 3ca15a40-d93c-4e23-8289-ff75d0d39b85 homes/billet", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			compute := strings.Repeat("e", workspace.IDLength)
			records := filepath.Join(t.TempDir(), "homes")

			// THE RECORD A NODE WITH THE BACKEND WROTE.
			writer, _ := homesRunnerAt(t, nil, &recordingHomes{where: tc.where}, records)
			if err := writer.recordHome(compute, req, tc.where); err != nil {
				t.Fatalf("recordHome: %v", err)
			}

			// THE SAME NODE STARTED AGAIN WITH node.ceph.homes REMOVED, its VMM gone.
			r, _ := homesRunnerAt(t, nil, nil, records)

			res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceDestroy,
				nodeapi.WorkspaceCommand{Compute: compute, Provider: config.ProviderFirecracker}, false)

			_, err := os.Stat(filepath.Join(records, compute+".json"))

			switch {
			case tc.released && (!res.OK || !res.Workspace.Stopped || !errors.Is(err, os.ErrNotExist)):
				t.Fatalf("the destroy answered %+v (record %v), want stopped and the record let go of", res, err)
			case !tc.released && (res.Workspace != nil && res.Workspace.Stopped || err != nil):
				t.Fatalf("the destroy answered %+v (record %v), want could-not-tell and the record kept", res, err)
			}
		})
	}
}

// learningSuspendingHost is a suspendingHost on a node that learns its own address; held says it
// has learned one.
type learningSuspendingHost struct {
	*suspendingHost

	held bool
}

func (h learningSuspendingHost) OwnAddress() (bool, bool) { return true, h.held }

// A RESUME ON A NODE STILL LEARNING ITS OWN ADDRESS IS ASKED AGAIN, never refused (#1511): a
// refused resume sends its workspace to recovery; once one is learned the resume goes ahead.
func TestAResumeOnANodeStillLearningItsOwnAddressIsAskedAgain(t *testing.T) {
	t.Parallel()

	for _, held := range []bool{false, true} {
		cmd := withGenerationKey(aLaunch())
		cmd.GenerationEvidence = &nodeapi.GenerationEvidence{}

		host := &suspendingHost{launchingHost: &launchingHost{fakeProvider: &fakeProvider{
			kind: config.ProviderFirecracker, live: map[string]*provider.Instance{}}}}
		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, learningSuspendingHost{host, held}, nil,
			WithGenerationSealers(fakeGenerationSealers))

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandWorkspaceResume, cmd, false)

		switch {
		case !held && (res.OK || res.Workspace == nil || !res.Workspace.NotAttempted ||
			!res.Workspace.NothingStarted || !strings.Contains(res.Error, "has learned none yet") || host.resumed != 0):
			t.Errorf("a resume on a node still learning its address answered %+v (%s) after %d resumes",
				res.Workspace, res.Error, host.resumed)
		case held && host.resumed != 1:
			t.Errorf("a resume on a node that has learned its address resumed %d times (%s), want once",
				host.resumed, res.Error)
		}
	}
}

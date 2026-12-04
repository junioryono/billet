package nodeplane

import (
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// WHAT A NODE CAN DO WITH WORKSPACES COUNTS ONLY AT THE WIRE THAT CARRIES THEIR
// COMMANDS: a capability a pairing below it sends is dropped, so nothing places a
// workspace on a node the plane will never send one.
func TestAWorkspaceCapabilityCountsOnlyAtTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	said := &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool"}

	if got := negotiatedWorkspaces(said, nodeapi.VersionWorkspaces-1); !reflect.DeepEqual(got, nodeapi.WorkspaceCapability{}) {
		t.Fatalf("a capability negotiated at %d was kept: %+v", nodeapi.VersionWorkspaces-1, got)
	}

	if got := negotiatedWorkspaces(said, nodeapi.VersionWorkspaces); !reflect.DeepEqual(got, *said) {
		t.Fatalf("a capability negotiated at %d was %+v, want %+v", nodeapi.VersionWorkspaces, got, *said)
	}

	if got := negotiatedWorkspaces(nil, nodeapi.VersionWorkspaces); !reflect.DeepEqual(got, nodeapi.WorkspaceCapability{}) {
		t.Fatalf("a registration that said nothing has a capability: %+v", got)
	}

	// SUSPENDING ONLY AT THE WIRE THAT SAYS IT: below, the rest is kept and it is not.
	suspends := &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool", Suspends: true}

	if got := negotiatedWorkspaces(suspends, nodeapi.VersionWorkspaceSuspends-1); !reflect.DeepEqual(got, *said) {
		t.Fatalf("a capability negotiated at %d was %+v, want %+v", nodeapi.VersionWorkspaceSuspends-1, got, *said)
	}

	// A NODE THAT SUSPENDS FORKS, at any wire it says it suspends at (#1150), AND IS PLACED
	// A SUSPEND ONLY FROM THE WIRE THAT SEALS ONE (#514): between the two it forks and
	// suspends nothing.
	forksAlone := *said
	forksAlone.Forks = true

	if got := negotiatedWorkspaces(suspends, nodeapi.VersionWorkspaceSuspends); !reflect.DeepEqual(got, forksAlone) {
		t.Fatalf("a capability negotiated at %d was %+v, want %+v", nodeapi.VersionWorkspaceSuspends, got,
			forksAlone)
	}

	if got := negotiatedWorkspaces(suspends, nodeapi.VersionSealedSuspends-1); !reflect.DeepEqual(got, forksAlone) {
		t.Fatalf("a capability negotiated at %d was %+v, want %+v", nodeapi.VersionSealedSuspends-1, got,
			forksAlone)
	}

	suspendsForks := *suspends
	suspendsForks.Forks = true

	if got := negotiatedWorkspaces(suspends, nodeapi.VersionSealedSuspends); !reflect.DeepEqual(got, suspendsForks) {
		t.Fatalf("a capability negotiated at %d was %+v, want %+v", nodeapi.VersionSealedSuspends, got,
			suspendsForks)
	}

	// FORKING APART FROM SUSPENDING ONLY AT THE WIRE THAT SAYS IT (VersionWorkspaceForks):
	// below, a node that forks and does not suspend is taken to fork nothing.
	forks := &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool", Forks: true}

	if got := negotiatedWorkspaces(forks, nodeapi.VersionWorkspaceForks-1); !reflect.DeepEqual(got, *said) {
		t.Fatalf("a capability negotiated at %d was %+v, want %+v", nodeapi.VersionWorkspaceForks-1, got, *said)
	}

	if got := negotiatedWorkspaces(forks, nodeapi.VersionWorkspaceForks); !reflect.DeepEqual(got, *forks) {
		t.Fatalf("a capability negotiated at %d was %+v, want %+v", nodeapi.VersionWorkspaceForks, got, *forks)
	}
}

// A WORKSPACE COMMAND IS NEVER QUEUED FOR A NODE THE PLANE DOES NOT KNOW, and says
// that nothing acted on it, so a start asked of a host that went away between being
// chosen and being asked keeps what it would have used; a kind that is not one is
// refused before anything is queued.
func TestAWorkspaceCommandNamesARegisteredNodeAndAWorkspaceKind(t *testing.T) {
	t.Parallel()

	p := New(nil, "test-deployment", time.Minute)

	res, took, err := p.WorkspaceCommand(t.Context(), "nowhere", nodeapi.CommandWorkspaceResume,
		nodeapi.WorkspaceCommand{Network: &nodeapi.WorkspaceNetwork{}}, WorkspaceDispatch{})
	if err != nil {
		t.Fatalf("a command for an unregistered node failed: %v", err)
	}

	if res.OK || res.Workspace == nil || !res.Workspace.NotAttempted || took != "" ||
		!strings.Contains(res.Error, "not registered") {
		t.Fatalf("a command for an unregistered node answered %+v taken by %q, want not attempted, "+
			"saying it is not registered", res, took)
	}

	if _, _, err := p.WorkspaceCommand(t.Context(), "nowhere", nodeapi.CommandLaunch,
		nodeapi.WorkspaceCommand{}, WorkspaceDispatch{}); err == nil {
		t.Fatalf("a job launch was accepted as a workspace command")
	}

	if _, ok := p.WorkspaceTargetOf("nowhere"); ok {
		t.Fatalf("an unregistered node is a workspace target")
	}
}

// A WORKSPACE'S VMM IS NEVER STARTED WITHOUT ITS NETWORK (#976): a launch, fork or
// resume naming none is refused before anything is queued, and one naming it is taken
// only by a process at VersionWorkspaceNetwork; an older one is never handed it, and
// the start says it was not delivered.
func TestAWorkspaceStartGoesOnlyToANodeThatReadsItsNetworkAndProvesItsFork(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceLaunch, nodeapi.CommandWorkspaceFork,
		nodeapi.CommandWorkspaceResume} {
		if _, _, err := p.WorkspaceCommand(t.Context(), "n1", kind, nodeapi.WorkspaceCommand{Compute: "c1"},
			WorkspaceDispatch{}); err == nil || !strings.Contains(err.Error(), "names none") {
			t.Errorf("a %s with no network = %v, want it refused before anything is queued", kind, err)
		}
	}

	register := func(version int, incarnation string) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, incarnation
		// A PROCESS THAT FORKS, so a fork is held to its wire alone here.
		node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Suspends: true}

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register at %d: %v", version, err)
		}
	}

	send := func(kind nodeapi.CommandKind) chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", kind,
				nodeapi.WorkspaceCommand{Compute: "c1", Network: &nodeapi.WorkspaceNetwork{
					Allow: []string{"registry.npmjs.org"}, PreviewPorts: []uint16{3000},
				}}, WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceLaunch, nodeapi.CommandWorkspaceFork,
		nodeapi.CommandWorkspaceResume} {
		// AT THE START-ON-STORE WIRE AND BELOW THE TOKEN'S: it would refuse the workspace's
		// token, and a start without one could never be given one later (#1001); every older
		// wire is refused for more besides (#1085).
		register(nodeapi.VersionRepositoryToken-1, "older-"+string(kind))
		answered := send(kind)

		if cmd, took, err := p.Poll(t.Context(), "n1", "older-"+string(kind)); err != nil || took {
			t.Fatalf("a process below the restore barrier's wire was handed %s, %t, %v", cmd.Kind, took, err)
		}

		if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") || res.Workspace == nil ||
			!res.Workspace.NotAttempted {
			t.Fatalf("the %s an older process was not handed answered %+v, want not delivered", kind, res)
		}

		// QUEUED UNDER A PROCESS AT THE BARRIER, polled by an older one that replaced it.
		register(nodeapi.Version, "current-"+string(kind))
		answered = send(kind)
		register(nodeapi.VersionRepositoryToken-1, "replacement-"+string(kind))

		if cmd, took, err := p.Poll(t.Context(), "n1", "replacement-"+string(kind)); err != nil || took {
			t.Fatalf("an older process that replaced one at the barrier was handed %s, %t, %v", cmd.Kind, took, err)
		}

		if res := <-answered; res.OK || res.Workspace == nil || !res.Workspace.NotAttempted {
			t.Fatalf("the %s an older replacement was not handed answered %+v, want not attempted", kind, res)
		}

		register(nodeapi.Version, "current-"+string(kind))
		answered = send(kind)

		cmd, took, err := p.Poll(t.Context(), "n1", "current-"+string(kind))
		if err != nil || !took || cmd.Kind != kind || cmd.Workspace == nil || cmd.Workspace.Network == nil ||
			cmd.Workspace.Network.Allow[0] != "registry.npmjs.org" {
			t.Fatalf("a process at the restore barrier's wire polled %+v, %t, %v, want the %s with its network", cmd,
				took, err, kind)
		}

		if err := p.Result("n1", "current-"+string(kind), nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
			t.Fatalf("result: %v", err)
		}

		if res := <-answered; !res.OK {
			t.Fatalf("the delivered %s answered %+v", kind, res)
		}
	}
}

// WHAT ONLY A NODE THAT SUSPENDS DOES GOES ONLY TO A PROCESS AT THE WIRE THAT SAYS IT
// (VersionWorkspaceSuspends, #1070): one at the restore barrier's wire is not handed it.
// AND A SUSPEND OR A RESUME ONLY TO ONE THAT SEALS ITS GENERATION (VersionSealedSuspends,
// #514): one a version below would ignore its key and write the generation in the clear.
func TestWhatOnlyASuspendingNodeDoesGoesOnlyToAProcessThatSaysIt(t *testing.T) {
	t.Parallel()

	for kind, floor := range map[nodeapi.CommandKind]int{
		nodeapi.CommandWorkspaceSuspend: nodeapi.VersionSealedSuspends, nodeapi.CommandWorkspaceResume: nodeapi.VersionSealedSuspends,
		nodeapi.CommandWorkspaceFork: nodeapi.VersionWorkspaceSuspends, nodeapi.CommandWorkspaceView: nodeapi.VersionWorkspaceSuspends,
		nodeapi.CommandWorkspaceReleaseView: nodeapi.VersionWorkspaceSuspends,
	} {
		p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
			WithCommandTimeout(5*time.Second))
		p.SetPollWindowForTest(50 * time.Millisecond)

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = floor-1, nodeapi.MinVersion, "older"

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register: %v", err)
		}

		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", kind, nodeapi.WorkspaceCommand{Compute: "c1",
				Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}}}, WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
			t.Fatalf("a process below the suspending wire was handed %s, %t, %v", cmd.Kind, took, err)
		}

		if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") {
			t.Fatalf("the %s an older process was not handed answered %+v, want not delivered", kind, res)
		}
	}
}

// A COMMAND WHOSE DISPATCH NAMES A FLOOR GOES ONLY TO A PROCESS AT IT: a workspace's
// teardown, whose checkout an older process would not let go of, says not delivered to
// one below it, and is taken by one at it.
func TestADispatchsFloorIsHeld(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(version int, incarnation string) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, incarnation

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register at %d: %v", version, err)
		}
	}

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceDestroy,
				nodeapi.WorkspaceCommand{Compute: "c1"}, WorkspaceDispatch{MinWire: nodeapi.VersionWorkspaceNetwork})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register(nodeapi.VersionWorkspaceNetwork-1, "older")
	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
		t.Fatalf("a process below the dispatch's floor was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") {
		t.Fatalf("the destroy an older process was not handed answered %+v, want not delivered", res)
	}

	register(nodeapi.VersionWorkspaceNetwork, "current")
	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "current")
	if err != nil || !took || cmd.Kind != nodeapi.CommandWorkspaceDestroy {
		t.Fatalf("a process at the floor polled %+v, %t, %v, want the destroy", cmd, took, err)
	}

	if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the delivered destroy answered %+v", res)
	}
}

// aToken is a repository token's delivery, whole.
func aToken() nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryRepositoryToken, Repository: "acme/web",
		Token: nodeapi.NewCredential("ghs_delivered"), ExpiresAt: time.Now().Add(time.Hour)}
}

func aSet() nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryWorkspaceSecrets, Secrets: &nodeapi.SecretSet{Epoch: 1,
		Sequence: 1, Entries: []nodeapi.SecretEntry{{Target: "env", Name: "API_KEY",
			Value: nodeapi.NewSecretBytes([]byte("value-delivered"))}}}}
}

// A DELIVERY THE PLANE DOES NOT DEFINE, OR ONE A COMMAND DOES NOT CARRY, is refused
// before anything is queued, answered not attempted: a kind nothing defines, a
// repository token missing what it reads, a delivery on a command that is not a
// workspace's start, and a deliver that delivers nothing (#1001).
func TestADeliveryIsRefusedBeforeAnythingIsQueued(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))

	network := &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}}
	unknown := aToken()
	unknown.Kind = "model-credential"
	noRepository := aToken()
	noRepository.Repository = ""
	noToken := aToken()
	noToken.Token = nodeapi.NewCredential("")
	noExpiry := aToken()
	noExpiry.ExpiresAt = time.Time{}

	for name, c := range map[string]struct {
		kind       nodeapi.CommandKind
		deliveries []nodeapi.WorkspaceDelivery
		says       string
		// repository is the workspace's, acme/web where empty.
		repository string
	}{
		"a kind nothing defines":          {nodeapi.CommandWorkspaceLaunch, []nodeapi.WorkspaceDelivery{unknown}, "which nothing defines", ""},
		"a token naming no repository":    {nodeapi.CommandWorkspaceFork, []nodeapi.WorkspaceDelivery{noRepository}, "names no repository", ""},
		"a token with no token":           {nodeapi.CommandWorkspaceResume, []nodeapi.WorkspaceDelivery{noToken}, "carries no token", ""},
		"a token with no expiry":          {nodeapi.CommandWorkspaceDeliver, []nodeapi.WorkspaceDelivery{noExpiry}, "when it expires", ""},
		"a delivery to a golden build":    {nodeapi.CommandGoldenBuild, []nodeapi.WorkspaceDelivery{aToken()}, "only a workspace's start", ""},
		"a delivery to a destroy":         {nodeapi.CommandWorkspaceDestroy, []nodeapi.WorkspaceDelivery{aToken()}, "only a workspace's start", ""},
		"a deliver that delivers nothing": {nodeapi.CommandWorkspaceDeliver, nil, "delivers nothing", ""},
		"two tokens":                      {nodeapi.CommandWorkspaceDeliver, []nodeapi.WorkspaceDelivery{aToken(), aToken()}, "more than one", ""},
		"two sets":                        {nodeapi.CommandWorkspaceDeliver, []nodeapi.WorkspaceDelivery{aSet(), aSet()}, "more than one", ""},
		"a set to a golden build":         {nodeapi.CommandGoldenBuild, []nodeapi.WorkspaceDelivery{aSet()}, "only a workspace's start", ""},
		"another repository's token":      {nodeapi.CommandWorkspaceLaunch, []nodeapi.WorkspaceDelivery{aToken()}, "to a workspace of acme/other", "acme/other"},
	} {
		if c.repository == "" {
			c.repository = "acme/web"
		}

		res, _, err := p.WorkspaceCommand(t.Context(), "n1", c.kind, nodeapi.WorkspaceCommand{Compute: "c1",
			Network: network, Repository: c.repository,
			Deliveries: c.deliveries}, WorkspaceDispatch{})
		if err != nil || res.OK || !strings.Contains(res.Error, c.says) || res.Workspace == nil ||
			!res.Workspace.NotAttempted {
			t.Errorf("%s = %+v, %v; want it answered not attempted saying %q, before anything is queued", name, res,
				err, c.says)
		}

		if strings.Contains(res.Error, "ghs_delivered") || strings.Contains(res.Error, "value-delivered") {
			t.Errorf("%s quoted a credential: %s", name, res.Error)
		}
	}
}

// A WORKSPACE'S SECRETS GO ONLY TO A PROCESS THAT TAKES THEM (VersionWorkspaceSecrets,
// #1008); a token goes only to one at the receiver's wire, which is above it
// (TestATokensDeliveryGoesOnlyToAProcessThatTakesIt).
func TestASetGoesOnlyToAProcessThatTakesIt(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(version int, incarnation string) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, incarnation

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register at %d: %v", version, err)
		}
	}

	send := func(deliveries ...nodeapi.WorkspaceDelivery) chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceDeliver,
				nodeapi.WorkspaceCommand{Compute: "c1", Repository: "acme/web", Deliveries: deliveries},
				WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register(nodeapi.VersionWorkspaceSecrets-1, "older")

	// A SET, never to it, with a token or alone.
	answered := send(aSet())

	if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
		t.Fatalf("a process below the secrets' wire was handed a set alone: %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") {
		t.Fatalf("the set alone an older process was not handed answered %+v, want not delivered", res)
	}

	answered = send(aToken(), aSet())

	if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
		t.Fatalf("a process below the secrets' wire was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") {
		t.Fatalf("the set an older process was not handed answered %+v, want not delivered", res)
	}

	register(nodeapi.VersionWorkspaceSecrets, "current")
	answered = send(aSet())

	cmd, took, err := p.Poll(t.Context(), "n1", "current")
	if err != nil || !took || cmd.Workspace == nil || len(cmd.Workspace.Deliveries) != 1 ||
		cmd.Workspace.Deliveries[0].Secrets == nil ||
		string(cmd.Workspace.Deliveries[0].Secrets.Entries[0].Value.Reveal()) != "value-delivered" {
		t.Fatalf("a process at the secrets' wire polled %+v, %t, %v, want the set whole", cmd, took, err)
	}

	if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the delivered set answered %+v", res)
	}
}

// A WORKSPACE'S START GOES ONLY TO A PROCESS AT THE TOKEN'S RECEIVER'S WIRE, WITH A TOKEN
// OR WITHOUT (#1191): one started below it without a token could never be given one, and
// the start is read against the process that takes it, which may have registered lower
// since its target was read.
func TestAWorkspacesStartWithoutATokenGoesOnlyToTheReceiversWire(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(version int, incarnation string) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, incarnation

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register at %d: %v", version, err)
		}
	}

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceLaunch,
				nodeapi.WorkspaceCommand{Compute: "c1", Workspace: "w1", Repository: "acme/web", Snapshot: "gold-1",
					Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}}},
				WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register(nodeapi.VersionTokenReceiver-1, "older")
	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
		t.Fatalf("a process below the receiver's wire was handed a start without a token: %s, %t, %v", cmd.Kind, took,
			err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") {
		t.Fatalf("the start an older process was not handed answered %+v, want not delivered", res)
	}

	register(nodeapi.VersionTokenReceiver, "current")
	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "current")
	if err != nil || !took || cmd.Kind != nodeapi.CommandWorkspaceLaunch {
		t.Fatalf("a process at the receiver's wire polled %+v, %t, %v, want the start", cmd, took, err)
	}

	if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the delivered start answered %+v", res)
	}
}

// A WORKSPACE'S TOKEN GOES ONLY TO A PROCESS THAT HANDS IT TO ITS GUEST'S RECEIVER
// (VersionTokenReceiver, #1191, above VersionRepositoryToken, #1001): a deliver is never
// handed to a process below it, which would merge the token into the guest's metadata,
// and is handed, the token whole, to one at it.
func TestATokensDeliveryGoesOnlyToAProcessThatTakesIt(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(version int, incarnation string) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, incarnation

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register at %d: %v", version, err)
		}
	}

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceDeliver,
				nodeapi.WorkspaceCommand{Compute: "c1", Repository: "acme/web",
					Deliveries: []nodeapi.WorkspaceDelivery{aToken()}}, WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register(nodeapi.VersionTokenReceiver-1, "older")
	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
		t.Fatalf("a process below the token's wire was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") || res.Workspace == nil ||
		!res.Workspace.NotAttempted {
		t.Fatalf("the deliver an older process was not handed answered %+v, want not delivered", res)
	}

	register(nodeapi.VersionTokenReceiver, "current")
	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "current")
	if err != nil || !took || cmd.Kind != nodeapi.CommandWorkspaceDeliver || cmd.Workspace == nil ||
		len(cmd.Workspace.Deliveries) != 1 || cmd.Workspace.Deliveries[0].Token.Reveal() != "ghs_delivered" {
		t.Fatalf("a process at the token's wire polled %+v, %t, %v, want the deliver with its token", cmd, took, err)
	}

	if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the delivered deliver answered %+v", res)
	}
}

// A VIEW, A RELEASE OR A FORK GOES ONLY TO A PROCESS THAT SAID IT FORKS (#1150), checked
// at delivery: one queued while a process that forks held the host, and taken by a
// replacement that does not, is never handed over, and is answered as nothing attempted.
func TestAViewGoesOnlyToAProcessThatForks(t *testing.T) {
	t.Parallel()

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceView, nodeapi.CommandWorkspaceReleaseView,
		nodeapi.CommandWorkspaceFork} {
		p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
			WithCommandTimeout(5*time.Second))
		p.SetPollWindowForTest(50 * time.Millisecond)

		register := func(forks bool, incarnation string) {
			t.Helper()

			node := releasedNode()
			node.Provider = config.ProviderFirecracker
			// AT THE TOKEN'S RECEIVER'S WIRE TOO, which a fork's start needs (#1191).
			node.Version, node.MinVersion, node.Incarnation = max(nodeapi.VersionWorkspaceForks,
				nodeapi.VersionTokenReceiver), nodeapi.MinVersion, incarnation
			node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Forks: forks}

			if _, err := p.Register(t.Context(), node); err != nil {
				t.Fatalf("register %s: %v", incarnation, err)
			}
		}

		body := nodeapi.WorkspaceCommand{Compute: "c1", Workspace: strings.Repeat("a", 32), View: strings.Repeat("b", 32),
			ViewWorkspace: strings.Repeat("a", 32), ViewSnap: "snap", Branch: "billet/fork",
			Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}}}

		send := func() chan nodeapi.CommandResult {
			answered := make(chan nodeapi.CommandResult, 1)

			go func() {
				res, _, err := p.WorkspaceCommand(t.Context(), "n1", kind, body, WorkspaceDispatch{})
				if err != nil {
					res.Error = err.Error()
				}

				answered <- res
			}()

			waitForQueued(t, p, "n1")

			return answered
		}

		// QUEUED FOR A PROCESS THAT FORKS, TAKEN BY ONE THAT DOES NOT.
		register(true, "forks")

		answered := send()

		register(false, "neither")

		if cmd, took, err := p.Poll(t.Context(), "n1", "neither"); err != nil || took {
			t.Fatalf("%s: a replacement that does not fork was handed %s, %t, %v", kind, cmd.Kind, took, err)
		}

		if res := <-answered; res.OK || res.Workspace == nil || !res.Workspace.NotAttempted ||
			!strings.Contains(res.Error, "not delivered") {
			t.Fatalf("%s: one a replacement that does not fork was not handed answered %+v, want not attempted",
				kind, res)
		}

		// AND A PROCESS THAT FORKS TAKES IT.
		register(true, "forks-again")

		answered = send()

		cmd, took, err := p.Poll(t.Context(), "n1", "forks-again")
		if err != nil || !took || cmd.Kind != kind {
			t.Fatalf("%s: a process that forks polled %+v, %t, %v", kind, cmd, took, err)
		}

		if err := p.Result("n1", "forks-again", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
			t.Fatalf("%s: result: %v", kind, err)
		}

		if res := <-answered; !res.OK {
			t.Fatalf("%s: the one a process that forks took answered %+v", kind, res)
		}
	}
}

// A REGISTRATION CARRIES FORKING TO THE LEDGER AS THE WIRE SAYS IT (#1150): a node that forks
// apart from suspending is recorded forking only at the forking wire, and a node that
// suspends is recorded forking at any wire it suspends at.
func TestARegistrationCarriesForkingAsTheWireSaysIt(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		version                     int
		forks, suspends, notRunning bool
		want                        bool
	}{
		"forking and running nothing":    {nodeapi.VersionWorkspaceForks, true, false, true, false},
		"suspending and running nothing": {nodeapi.VersionWorkspaceSuspends, false, true, true, false},
		"forking below the forking wire": {nodeapi.VersionWorkspaceForks - 1, true, false, false, false},
		"forking at the forking wire":    {nodeapi.VersionWorkspaceForks, true, false, false, true},
		"suspending at its own wire":     {nodeapi.VersionWorkspaceSuspends, false, true, false, true},
		"neither":                        {nodeapi.VersionWorkspaceForks, false, false, false, false},
	} {
		reg := &recordingRegistrar{}
		p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(reg))

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion = c.version, nodeapi.MinVersion
		node.Workspaces = &nodeapi.WorkspaceCapability{Runs: !c.notRunning, Forks: c.forks, Suspends: c.suspends}

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("%s: register: %v", name, err)
		}

		reg.mu.Lock()
		got := reg.last.ForksWorkspaces
		reg.mu.Unlock()

		if got != c.want {
			t.Errorf("%s: the registration carried forking %t, want %t", name, got, c.want)
		}
	}
}

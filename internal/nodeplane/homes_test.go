package nodeplane

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// HOMES COUNT ONLY AT THE WIRE THAT CARRIES THEM: a pairing below VersionHomes is taken
// to attach none, and the rest of what it said is kept.
func TestAHomesCapabilityCountsOnlyAtTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	said := &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool", Suspends: true,
		Browsers: true, Homes: []nodeapi.HomeBackend{{Kind: config.HomesEFS}}}

	below := negotiatedWorkspaces(said, nodeapi.VersionHomes-1)
	if below.Homes != nil || !below.Runs || !below.Browsers {
		t.Errorf("a capability negotiated at %d was %+v, want it whole but for its homes", nodeapi.VersionHomes-1, below)
	}

	if at := negotiatedWorkspaces(said, nodeapi.VersionHomes); !at.ServesHome(config.HomesEFS) {
		t.Errorf("a capability negotiated at %d lost its homes: %+v", nodeapi.VersionHomes, at)
	}
}

// A CEPHFS HOME COUNTS ONLY FROM THE WIRE AT WHICH THE CONTROL PLANE PROVISIONS IT
// (#1157): a node below it provisions its own, so it is taken to attach no cephfs home and
// is placed no cephfs workspace; its EFS homes are kept, and what it said is not changed.
func TestACephFSHomeCountsOnlyFromTheWireThatCarriesItsKey(t *testing.T) {
	t.Parallel()

	said := &nodeapi.WorkspaceCapability{Runs: true, Homes: []nodeapi.HomeBackend{{Kind: config.HomesCephFS},
		{Kind: config.HomesEFS}}}

	below := negotiatedWorkspaces(said, nodeapi.VersionPlaneHomes-1)
	if below.ServesHome(config.HomesCephFS) || !below.ServesHome(config.HomesEFS) {
		t.Errorf("a capability negotiated at %d serves %+v, want efs alone", nodeapi.VersionPlaneHomes-1, below.Homes)
	}

	if len(said.Homes) != 2 || said.Homes[0].Kind != config.HomesCephFS || said.Homes[1].Kind != config.HomesEFS {
		t.Errorf("negotiating changed what the node said: %+v", said.Homes)
	}

	if at := negotiatedWorkspaces(said, nodeapi.VersionPlaneHomes); !at.ServesHome(config.HomesCephFS) {
		t.Errorf("a capability negotiated at %d lost its cephfs home: %+v", nodeapi.VersionPlaneHomes, at.Homes)
	}
}

// A CEPHFS HOME'S KEY GOES ONLY TO A PROCESS AT THE WIRE THAT TAKES ONE, judged when it
// is taken: a process a version behind is not handed it, for its wire, whatever it said.
func TestACephFSKeyIsHandedOnlyToAProcessAtItsWire(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(incarnation string, version int) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, incarnation
		node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true,
			Homes: []nodeapi.HomeBackend{{Kind: config.HomesCephFS}}}

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register %s: %v", incarnation, err)
		}
	}

	deliver := nodeapi.WorkspaceCommand{Compute: "c1", Workspace: "w1", Repository: "acme/web", Snapshot: "gold-1",
		Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}},
		Deliveries: nodeapi.WorkspaceDeliveries{{Kind: nodeapi.DeliveryHome, Home: &nodeapi.HomeDelivery{
			Backend: config.HomesCephFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7},
			Ceph: &nodeapi.CephHomeDelivery{FSID: "3ca15a40-d93c-4e23-8289-ff75d0d39b85",
				Monitors: []string{"10.20.0.5:3300"}, FS: "homes", Path: "/volumes/billet/h1/x",
				Entity: "billet-home-homes-billet-h1-c1", Key: nodeapi.NewCredential("AQBzZWNyZXR0aRAAMDEyMzQ1Njc4OWFiY2RlZg==")},
		}}}}

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			// A DELIVER, whose floor is the home's alone: a start's is the token's receiver's,
			// above it (#1191).
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceDeliver, deliver,
				WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register("behind", nodeapi.VersionPlaneHomes-1)
	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "behind"); err != nil || took {
		t.Fatalf("a process a version behind was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "this command needs 75") {
		t.Fatalf("a key a process a version behind was not handed answered %+v, want its wire named", res)
	}

	register("at", nodeapi.VersionPlaneHomes)
	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "at")
	if err != nil || !took || cmd.Workspace == nil || !cmd.Workspace.Deliveries.Has(nodeapi.DeliveryHome) {
		t.Fatalf("a process at the wire polled %+v, %t, %v, want the home", cmd, took, err)
	}

	if err := p.Result("n1", "at", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the delivered home answered %+v", res)
	}
}

// A HOME'S PERSISTED DIRECTORIES ARE HANDED ONLY TO A PROCESS AT THE WIRE THAT NAMES THEM TO
// ITS GUEST (VersionHomePersist, #1339), checked when the command is taken: one a version
// behind would drop them unsaid.
func TestAHomesPersistedDirectoriesAreHandedOnlyToAProcessAtTheirWire(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(incarnation string, version int) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, incarnation
		node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true,
			Homes: []nodeapi.HomeBackend{{Kind: config.HomesCephFS}}}

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register %s: %v", incarnation, err)
		}
	}

	deliver := nodeapi.WorkspaceCommand{Compute: "c1", Workspace: "w1", Repository: "acme/web", Snapshot: "gold-1",
		Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}},
		Deliveries: nodeapi.WorkspaceDeliveries{{Kind: nodeapi.DeliveryHome, Home: &nodeapi.HomeDelivery{
			Backend: config.HomesCephFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7}, Persist: []string{".aws/sso"},
			Ceph: &nodeapi.CephHomeDelivery{FSID: "3ca15a40-d93c-4e23-8289-ff75d0d39b85",
				Monitors: []string{"10.20.0.5:3300"}, FS: "homes", Path: "/volumes/billet/h1/x",
				Entity: "billet-home-homes-billet-h1-c1", Key: nodeapi.NewCredential("AQBzZWNyZXR0aRAAMDEyMzQ1Njc4OWFiY2RlZg==")},
		}}}}

	// A DELIVER NAMING A LIST IS REFUSED BEFORE ANYTHING IS QUEUED, as its node would refuse it.
	register("behind", nodeapi.VersionHomePersist-1)

	if res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceDeliver, deliver,
		WorkspaceDispatch{}); err != nil || res.OK || !strings.Contains(res.Error, "only a launch or a fork does") {
		t.Fatalf("a deliver naming a list answered %+v, %v; want it refused unqueued", res, err)
	}

	if _, took, err := p.Poll(t.Context(), "n1", "behind"); err != nil || took {
		t.Fatalf("a refused deliver was queued: %t, %v", took, err)
	}

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceLaunch, deliver,
				WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "behind"); err != nil || took {
		t.Fatalf("a process a version behind was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, fmt.Sprintf("this command needs %d",
		nodeapi.VersionHomePersist)) {
		t.Fatalf("a list a process a version behind was not handed answered %+v, want its wire named", res)
	}

	register("at", nodeapi.VersionHomePersist)
	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "at")
	if err != nil || !took || cmd.Workspace == nil || !cmd.Workspace.Deliveries.Has(nodeapi.DeliveryHome) {
		t.Fatalf("a process at the wire polled %+v, %t, %v, want the home", cmd, took, err)
	}

	if err := p.Result("n1", "at", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the delivered home answered %+v", res)
	}
}

// A HOME'S PERSISTED DIRECTORIES RIDE A LAUNCH OR A FORK ALONE (#1339): the plane queues
// either, and refuses a resume or a deliver naming them, as its node would.
func TestOnlyALaunchOrAForkCarriesAHomesPersistedDirectories(t *testing.T) {
	t.Parallel()

	body := nodeapi.WorkspaceCommand{Compute: "c1", Workspace: "w1", Repository: "acme/web",
		Deliveries: nodeapi.WorkspaceDeliveries{{Kind: nodeapi.DeliveryHome, Home: &nodeapi.HomeDelivery{
			Backend: config.HomesCephFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7}, Persist: []string{".aws/sso"},
			Ceph: &nodeapi.CephHomeDelivery{FSID: "3ca15a40-d93c-4e23-8289-ff75d0d39b85",
				Monitors: []string{"10.20.0.5:3300"}, FS: "homes", Path: "/volumes/billet/h1/x",
				Entity: "billet-home-homes-billet-h1-c1", Key: nodeapi.NewCredential("AQBzZWNyZXR0aRAAMDEyMzQ1Njc4OWFiY2RlZg==")},
		}}}}

	for kind, refused := range map[nodeapi.CommandKind]bool{
		nodeapi.CommandWorkspaceLaunch: false, nodeapi.CommandWorkspaceFork: false,
		nodeapi.CommandWorkspaceResume: true, nodeapi.CommandWorkspaceDeliver: true,
	} {
		why := refusedDeliveries(kind, body)
		if got := strings.Contains(why, "only a launch or a fork does"); got != refused {
			t.Errorf("a %s carrying persisted directories answered %q, want refused %t", kind, why, refused)
		}
	}
}

// ON A DEPLOYMENT WHOSE WORKSPACES HAVE HOMES, A NODE THAT DOES NOT ATTACH ITS BACKEND RUNS
// NO WORKSPACE, so placement never picks it (#513); one that lists it does; and a
// deployment with no homes places as before. A browser session needs no home.
func TestANodeThatAttachesNoHomeOfTheBackendRunsNoWorkspace(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, deploymentHomes string
		version               int
		homes                 []nodeapi.HomeBackend
		wantRuns              bool
	}{
		{"homes listed", config.HomesEFS, nodeapi.VersionHomes, []nodeapi.HomeBackend{{Kind: config.HomesEFS}}, true},
		{"none listed", config.HomesEFS, nodeapi.VersionHomes, nil, false},
		{"another listed", config.HomesEFS, nodeapi.VersionHomes, []nodeapi.HomeBackend{{Kind: config.HomesCephFS}},
			false},
		{"listed below the wire", config.HomesEFS, nodeapi.VersionHomes - 1,
			[]nodeapi.HomeBackend{{Kind: config.HomesEFS}}, false},
		{"a deployment without homes", "", nodeapi.VersionHomes, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reg := &recordingRegistrar{}
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(reg),
				WithHomes(tc.deploymentHomes))

			node := releasedNode()
			node.Provider = config.ProviderFirecracker
			node.Version, node.MinVersion = tc.version, nodeapi.MinVersion
			node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool",
				Browsers: true, Homes: tc.homes}

			if _, err := p.Register(t.Context(), node); err != nil {
				t.Fatalf("Register: %v", err)
			}

			reg.mu.Lock()
			got := reg.last
			reg.mu.Unlock()

			if got.RunsWorkspaces != tc.wantRuns {
				t.Errorf("RunsWorkspaces = %v, want %v", got.RunsWorkspaces, tc.wantRuns)
			}

			if !got.RunsBrowsers || !got.BuildsGoldens {
				t.Errorf("a node's homes changed what else it does: %+v", got)
			}
		})
	}
}

// aHomeDeliver is a deliver carrying an EFS home alone, as a renewal is.
func aHomeDeliver() nodeapi.WorkspaceCommand {
	return nodeapi.WorkspaceCommand{Compute: "c1", Workspace: "w1", Repository: "acme/web",
		Deliveries: nodeapi.WorkspaceDeliveries{{Kind: nodeapi.DeliveryHome, Home: &nodeapi.HomeDelivery{
			Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7},
			EFS: &nodeapi.EFSHomeDelivery{
				FileSystem: "fs-0123456789abcdef0", Region: "us-west-2", AccessPoint: "fsap-0123456789abcdef0",
				AccessPointARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/fsap-0123456789abcdef0",
				MountTargets:   []string{"10.2.1.10"}, UID: 1000000001, AccessKeyID: "ASIAEXAMPLEEXAMPLE12",
				SecretAccessKey: nodeapi.NewCredential("s"), SessionToken: nodeapi.NewCredential("t"),
				ExpiresAt: time.Now().Add(time.Hour),
			},
		}}}}
}

// A HOME IS HANDED ONLY TO A PROCESS THAT LISTED ITS BACKEND, judged when the process
// takes it: one registered since the controller minted, at the homes' wire but listing
// none, is not handed it, and the command says it was not delivered; one that lists it
// takes it.
func TestAHomeIsHandedOnlyToAProcessThatAttachesIt(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(incarnation string, homes []nodeapi.HomeBackend) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = nodeapi.VersionHomes, nodeapi.MinVersion, incarnation
		node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Homes: homes}

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register %s: %v", incarnation, err)
		}
	}

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceDeliver, aHomeDeliver(),
				WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register("lists-none", nil)
	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "lists-none"); err != nil || took {
		t.Fatalf("a process that lists no home was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "attaches no efs home") || res.Workspace == nil ||
		!res.Workspace.NotAttempted {
		t.Fatalf("the home a process that lists none was not handed answered %+v, want not delivered", res)
	}

	register("lists-efs", []nodeapi.HomeBackend{{Kind: config.HomesEFS}})
	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "lists-efs")
	if err != nil || !took || cmd.Workspace == nil || !cmd.Workspace.Deliveries.Has(nodeapi.DeliveryHome) {
		t.Fatalf("a process that lists efs polled %+v, %t, %v, want the home", cmd, took, err)
	}

	if err := p.Result("n1", "lists-efs", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the delivered home answered %+v", res)
	}
}

// A HOME, A NAME OR A CONVERSATION ON A COMMAND THAT DOES NOT CARRY ONE IS REFUSED BEFORE
// ANYTHING IS QUEUED, and a destroy's home naming a credential is too.
func TestHomeFieldsOnTheWrongCommandAreRefusedUnqueued(t *testing.T) {
	t.Parallel()

	named := &nodeapi.HomeDelivery{Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7},
		EFS: &nodeapi.EFSHomeDelivery{FileSystem: "fs-0123456789abcdef0", AccessPoint: "fsap-0123456789abcdef0"}}

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceDestroy, nodeapi.CommandWorkspaceDestroySaved,
		nodeapi.CommandWorkspaceSuspend} {
		if why := refusedHomeFields(kind, nodeapi.WorkspaceCommand{Home: named}); why != "" {
			t.Fatalf("a %s naming a home without a credential was refused: %s", kind, why)
		}
	}

	withKeys := *aHomeDeliver().Deliveries[0].Home

	for name, tc := range map[string]struct {
		kind nodeapi.CommandKind
		body nodeapi.WorkspaceCommand
	}{
		"a home on a launch": {nodeapi.CommandWorkspaceLaunch, nodeapi.WorkspaceCommand{Home: named}},
		"a generation key on a launch": {nodeapi.CommandWorkspaceLaunch,
			nodeapi.WorkspaceCommand{GenerationKey: nodeapi.NewCredential("a2V5"), GenerationKeyID: "dk"}},
		"a generation key's id on a destroy": {nodeapi.CommandWorkspaceDestroy,
			nodeapi.WorkspaceCommand{GenerationKeyID: "dk"}},
		"a home on a deliver":      {nodeapi.CommandWorkspaceDeliver, nodeapi.WorkspaceCommand{Home: named}},
		"a credential on destroy":  {nodeapi.CommandWorkspaceDestroy, nodeapi.WorkspaceCommand{Home: &withKeys}},
		"a name on a destroy":      {nodeapi.CommandWorkspaceDestroy, nodeapi.WorkspaceCommand{Name: "w"}},
		"a conversation on a find": {nodeapi.CommandWorkspaceFind, nodeapi.WorkspaceCommand{AgentConversation: "c"}},
		"a resume on a destroy": {nodeapi.CommandWorkspaceDestroy,
			nodeapi.WorkspaceCommand{AgentConversation: "c", AgentResume: true}},
		"a resume naming no conversation": {nodeapi.CommandWorkspaceLaunch,
			nodeapi.WorkspaceCommand{Name: "w", AgentResume: true}},
		"a name beside a destroy's home": {nodeapi.CommandWorkspaceDestroy,
			nodeapi.WorkspaceCommand{Home: named, Name: "w"}},
	} {
		if why := refusedHomeFields(tc.kind, tc.body); why == "" {
			t.Errorf("%s was accepted", name)
		}
	}

	// A GENERATION KEY RIDES A SUSPEND OR A RESUME (#514).
	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceSuspend, nodeapi.CommandWorkspaceResume} {
		if why := refusedHomeFields(kind, nodeapi.WorkspaceCommand{GenerationKey: nodeapi.NewCredential("a2V5"),
			GenerationKeyID: "dk"}); why != "" {
			t.Errorf("a %s carrying its generation key was refused: %s", kind, why)
		}
	}

	for _, kind := range []nodeapi.CommandKind{nodeapi.CommandWorkspaceLaunch, nodeapi.CommandWorkspaceResume,
		nodeapi.CommandWorkspaceFork} {
		if why := refusedHomeFields(kind, nodeapi.WorkspaceCommand{Name: "w", AgentConversation: "c"}); why != "" {
			t.Errorf("a %s naming its workspace was refused: %s", kind, why)
		}

		if why := refusedHomeFields(kind, nodeapi.WorkspaceCommand{AgentConversation: "c",
			AgentResume: true}); why != "" {
			t.Errorf("a %s resuming its conversation was refused: %s", kind, why)
		}
	}
}

// WHAT A PROCESS ATTACHES IS SAID BY THAT PROCESS: a registration that names no incarnation
// keeps the name's process, and neither gives it homes it never listed nor takes them away.
func TestOnlyANamedProcessSaysWhatHomesItAttaches(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}))

	register := func(incarnation string, homes []nodeapi.HomeBackend) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = nodeapi.VersionHomes, nodeapi.MinVersion, incarnation
		node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Homes: homes}

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register %q: %v", incarnation, err)
		}
	}

	register("lists-none", nil)
	register("", []nodeapi.HomeBackend{{Kind: config.HomesEFS}})

	if target, ok := p.WorkspaceTargetOf("n1"); !ok || target.ServesHome(config.HomesEFS) {
		t.Fatalf("a registration naming no process gave the named one homes: %+v, %v", target, ok)
	}

	register("lists-efs", []nodeapi.HomeBackend{{Kind: config.HomesEFS}})
	register("", nil)

	if target, ok := p.WorkspaceTargetOf("n1"); !ok || !target.ServesHome(config.HomesEFS) {
		t.Fatalf("a registration naming no process took the named one's homes away: %+v, %v", target, ok)
	}
}

// WHAT ONLY A START NAMES RAISES ITS FLOOR TO THE HOMES' WIRE, each field alone, so a
// process below it, which would read none of them, is never handed one.
func TestWhatAStartNamesNeedsTheHomesWire(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]nodeapi.WorkspaceCommand{
		"a name":         {Name: "w"},
		"a conversation": {AgentConversation: "c"},
		"a resume":       {AgentResume: true},
	} {
		if !namesItsStart(body) {
			t.Errorf("%s does not raise a start's floor", name)
		}
	}

	if namesItsStart(nodeapi.WorkspaceCommand{Compute: "c1", Workspace: "w1"}) {
		t.Error("a start naming none of them raises its floor")
	}
}

// NO DESTROY IS HELD FOR ITS NODE'S HOMES (#1215): the control plane revokes a cephfs key
// itself, on the compute's proof, so a destroy naming a cephfs home goes to a process a
// version behind the key's wire and to one that lists no homes alike.
func TestADestroyNamingACephFSHomeIsHeldForNoNodesHomes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		version int
		homes   []nodeapi.HomeBackend
	}{
		{"a version behind the key's wire", nodeapi.VersionPlaneHomes - 1, []nodeapi.HomeBackend{{Kind: config.HomesCephFS}}},
		{"at the homes' first wire", nodeapi.VersionHomes, nil},
		{"listing no homes", nodeapi.Version, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
				WithCommandTimeout(5*time.Second))
			p.SetPollWindowForTest(50 * time.Millisecond)

			node := releasedNode()
			node.Provider = config.ProviderFirecracker
			node.Version, node.MinVersion, node.Incarnation = tc.version, nodeapi.MinVersion, "inc"
			node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Homes: tc.homes}

			if _, err := p.Register(t.Context(), node); err != nil {
				t.Fatalf("Register: %v", err)
			}

			answered := make(chan nodeapi.CommandResult, 1)

			go func() {
				res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceDestroy,
					nodeapi.WorkspaceCommand{Compute: strings.Repeat("c", 32), Home: &nodeapi.HomeDelivery{
						Backend: config.HomesCephFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7}}},
					WorkspaceDispatch{MinWire: nodeapi.VersionWorkspaceStore})
				if err != nil {
					res.Error = err.Error()
				}

				answered <- res
			}()

			waitForQueued(t, p, "n1")

			cmd, took, err := p.Poll(t.Context(), "n1", "inc")
			if err != nil || !took || cmd.Kind != nodeapi.CommandWorkspaceDestroy {
				t.Fatalf("the destroy was not handed over: %+v, %t, %v", cmd, took, err)
			}

			if err := p.Result("n1", "inc", nodeapi.CommandResult{ID: cmd.ID, OK: true,
				Workspace: &nodeapi.WorkspaceResult{Stopped: true}}); err != nil {
				t.Fatalf("result: %v", err)
			}

			if res := <-answered; !res.OK || res.Workspace == nil || !res.Workspace.Stopped {
				t.Fatalf("the destroy answered %+v", res)
			}
		})
	}
}

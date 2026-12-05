package nodeplane

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// A NODE'S OWN ADDRESS IS RECORDED AS ITS REGISTRATION SAID IT ONLY AT THE WIRE THAT SAYS IT
// (#1437): below it, unknown whatever it sent; at it, absent is a node that learns none, and a
// word the wire does not send is one that could not tell, never yes.
func TestANodesOwnAddressIsReadOnlyAtTheWireThatSaysIt(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		version int
		said    string
		want    string
	}{
		{"refused at the wire", nodeapi.VersionOwnAddress, nodeapi.OwnAddressRefused, alloc.OwnAddressYes},
		{"unlearned at the wire", nodeapi.VersionOwnAddress, nodeapi.OwnAddressUnlearned, alloc.OwnAddressCouldNotTell},
		{"absent at the wire", nodeapi.VersionOwnAddress, "", alloc.OwnAddressNo},
		{"another word at the wire", nodeapi.VersionOwnAddress, "no", alloc.OwnAddressCouldNotTell},
		{"refused below the wire", nodeapi.VersionOwnAddress - 1, nodeapi.OwnAddressRefused, ""},
		{"absent below the wire", nodeapi.VersionOwnAddress - 1, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reg := &recordingRegistrar{}
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(reg))

			node := releasedNode()
			node.Provider = config.ProviderFirecracker
			node.Version, node.MinVersion = tc.version, nodeapi.MinVersion
			node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool",
				OwnAddress: tc.said}

			if _, err := p.Register(t.Context(), node); err != nil {
				t.Fatalf("Register: %v", err)
			}

			reg.mu.Lock()
			got := reg.last
			reg.mu.Unlock()

			if got.OwnAddress != tc.want || !got.RunsWorkspaces {
				t.Errorf("recorded own address %q (runs %v), want %q", got.OwnAddress, got.RunsWorkspaces, tc.want)
			}
		})
	}
}

// UNDER THE REQUIREMENT A WORKSPACE'S START GOES ONLY TO A PROCESS THAT SAID IT REFUSES ITS OWN
// ADDRESS, judged when it is taken (#1437): placement read the process registered then, and one
// that replaced it saying less, or too old to say, is answered not attempted. A deployment that
// requires nothing delivers it as before.
func TestAWorkspaceStartGoesOnlyToAProcessThatRefusesItsOwnAddress(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		required  bool
		version   int
		said      string
		delivered bool
	}{
		{"refused", true, nodeapi.VersionOwnAddress, nodeapi.OwnAddressRefused, true},
		{"unlearned", true, nodeapi.VersionOwnAddress, nodeapi.OwnAddressUnlearned, false},
		{"learns none", true, nodeapi.VersionOwnAddress, "", false},
		{"too old to say", true, nodeapi.VersionOwnAddress - 1, nodeapi.OwnAddressRefused, false},
		{"nothing required", false, nodeapi.VersionOwnAddress, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
				WithCommandTimeout(5*time.Second), WithOwnAddressRequired(tc.required))
			p.SetPollWindowForTest(50 * time.Millisecond)

			node := releasedNode()
			node.Provider = config.ProviderFirecracker
			node.Version, node.MinVersion, node.Incarnation = tc.version, nodeapi.MinVersion, "n1-1"
			node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, OwnAddress: tc.said}

			if _, err := p.Register(t.Context(), node); err != nil {
				t.Fatalf("register: %v", err)
			}

			launch := nodeapi.WorkspaceCommand{Compute: "c1", Workspace: "w1", Repository: "acme/web",
				Snapshot: "gold-1", Network: &nodeapi.WorkspaceNetwork{Allow: []string{}, PreviewPorts: []uint16{}}}

			answered := make(chan nodeapi.CommandResult, 1)

			go func() {
				res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandWorkspaceLaunch, launch,
					WorkspaceDispatch{})
				if err != nil {
					res.Error = err.Error()
				}

				answered <- res
			}()

			waitForQueued(t, p, "n1")

			cmd, took, err := p.Poll(t.Context(), "n1", "n1-1")
			if err != nil || took != tc.delivered {
				t.Fatalf("the process polled %s, %t, %v; want delivered %t", cmd.Kind, took, err, tc.delivered)
			}

			if tc.delivered {
				if err := p.Result("n1", "n1-1", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
					t.Fatalf("result: %v", err)
				}

				if res := <-answered; !res.OK {
					t.Fatalf("the delivered start answered %+v", res)
				}

				return
			}

			res := <-answered
			if res.OK || res.Workspace == nil || !res.Workspace.NotAttempted ||
				!strings.Contains(res.Error, "has not said it refuses its own public address") {
				t.Fatalf("a start held from the process answered %+v, want it not attempted and why", res)
			}
		})
	}
}

// THE ANSWER A START IS DELIVERED ON IS THE TAKING PROCESS'S OWN, read when it is taken (#1437): a
// registration naming no process cannot lend its yes to the one that runs, and a process that
// registered again saying less after the start was queued is not handed it.
func TestAStartIsDeliveredOnTheTakingProcesssOwnAnswer(t *testing.T) {
	t.Parallel()

	reg := &recordingRegistrar{}
	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(reg),
		WithCommandTimeout(5*time.Second), WithOwnAddressRequired(true))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(incarnation, said string) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation = nodeapi.VersionOwnAddress, nodeapi.MinVersion, incarnation
		node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, OwnAddress: said}

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register %q: %v", incarnation, err)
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

	held := func(answered chan nodeapi.CommandResult, incarnation, why string) {
		t.Helper()

		if cmd, took, err := p.Poll(t.Context(), "n1", incarnation); err != nil || took {
			t.Fatalf("%s: the process was handed %s, %t, %v", why, cmd.Kind, took, err)
		}

		if res := <-answered; res.OK || res.Workspace == nil || !res.Workspace.NotAttempted {
			t.Fatalf("%s: the start answered %+v, want it not attempted", why, res)
		}
	}

	// A NAMELESS YES LENDS NOTHING to the named process that could not tell.
	register("n1-1", nodeapi.OwnAddressUnlearned)
	register("", nodeapi.OwnAddressRefused)

	// AND THE LEDGER IS NOT TOLD YES EITHER, which placement reads.
	reg.mu.Lock()
	recorded := reg.last.OwnAddress
	reg.mu.Unlock()

	if recorded != alloc.OwnAddressCouldNotTell {
		t.Fatalf("a nameless yes was recorded as %q, want could-not-tell", recorded)
	}

	held(send(), "n1-1", "a nameless registration said yes")

	// A YES WHEN QUEUED, A NEW PROCESS SAYING LESS WHEN TAKEN: held.
	register("n1-2", nodeapi.OwnAddressRefused)
	answered := send()
	register("n1-3", nodeapi.OwnAddressUnlearned)
	held(answered, "n1-3", "the process registered again saying less after the start was queued")

	// A NAMELESS YES AFTER A NAMED ONE vouches for nothing either: the process is held until it says
	// yes again itself.
	register("n1-5", nodeapi.OwnAddressRefused)
	register("", nodeapi.OwnAddressRefused)
	held(send(), "n1-5", "a nameless registration said yes after the named process did")

	// A NAMELESS ONE MAY SAY LESS: the yes it follows is taken back.
	register("n1-4", nodeapi.OwnAddressRefused)
	register("", nodeapi.OwnAddressUnlearned)
	held(send(), "n1-4", "a nameless registration said less")
}

// UNDER THE REQUIREMENT A BROWSER SESSION'S START AND A GOLDEN BUILD GO ONLY TO A PROCESS THAT SAID
// IT REFUSES ITS OWN ADDRESS (#1511), as a workspace's start does: one that has learned none is
// answered not attempted, and a deployment that requires nothing delivers both as before.
func TestASessionsStartAndABuildGoOnlyToAProcessThatRefusesItsOwnAddress(t *testing.T) {
	t.Parallel()

	starts := map[nodeapi.CommandKind]nodeapi.WorkspaceCommand{
		nodeapi.CommandBrowserLaunch: aBrowserStart(),
		nodeapi.CommandGoldenBuild:   {Compute: "c1", Image: "img", VCPU: 2, Memory: 4 * config.GiB},
	}

	for _, tc := range []struct {
		name      string
		required  bool
		said      string
		delivered bool
	}{
		{"refused", true, nodeapi.OwnAddressRefused, true},
		{"unlearned", true, nodeapi.OwnAddressUnlearned, false},
		{"learns none", true, "", false},
		{"nothing required", false, nodeapi.OwnAddressUnlearned, true},
	} {
		for kind, body := range starts {
			t.Run(tc.name+" "+string(kind), func(t *testing.T) {
				t.Parallel()

				p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
					WithCommandTimeout(5*time.Second), WithOwnAddressRequired(tc.required))
				p.SetPollWindowForTest(50 * time.Millisecond)

				node := releasedNode()
				node.Provider = config.ProviderFirecracker
				node.Version, node.MinVersion, node.Incarnation = nodeapi.Version, nodeapi.MinVersion, "n1-1"
				node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool",
					Browsers: true, OwnAddress: tc.said}

				if _, err := p.Register(t.Context(), node); err != nil {
					t.Fatalf("register: %v", err)
				}

				answered := make(chan nodeapi.CommandResult, 1)

				go func() {
					res, _, err := p.WorkspaceCommand(t.Context(), "n1", kind, body, WorkspaceDispatch{})
					if err != nil {
						res.Error = err.Error()
					}

					answered <- res
				}()

				waitForQueued(t, p, "n1")

				cmd, took, err := p.Poll(t.Context(), "n1", "n1-1")
				if err != nil || took != tc.delivered {
					t.Fatalf("the process polled %s, %t, %v; want delivered %t", cmd.Kind, took, err, tc.delivered)
				}

				if tc.delivered {
					if cmd.Kind != kind {
						t.Fatalf("the process was handed %s, want %s", cmd.Kind, kind)
					}

					if err := p.Result("n1", "n1-1", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
						t.Fatalf("result: %v", err)
					}

					if res := <-answered; !res.OK {
						t.Fatalf("the delivered %s answered %+v", kind, res)
					}

					return
				}

				res := <-answered
				if res.OK || res.Workspace == nil || !res.Workspace.NotAttempted ||
					!strings.Contains(res.Error, "has not said it refuses its own public address") {
					t.Fatalf("a %s held from the process answered %+v, want it not attempted and why", kind, res)
				}
			})
		}
	}
}

// WHAT STARTS NO GUEST IS DELIVERED WHATEVER THE PROCESS SAYS OF ITS OWN ADDRESS (#1511): a
// destroy proves a compute gone and a capture finishes a build, and holding either would leave
// compute charged that nobody can end.
func TestWhatStartsNoGuestGoesToAProcessStillLearningItsOwnAddress(t *testing.T) {
	t.Parallel()

	for kind, body := range map[nodeapi.CommandKind]nodeapi.WorkspaceCommand{
		nodeapi.CommandWorkspaceDestroy: {Compute: "c1", Workspace: "w1"},
		nodeapi.CommandGoldenCapture:    {Compute: "c1", Snapshot: "gold-1"},
	} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()

			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
				WithCommandTimeout(5*time.Second), WithOwnAddressRequired(true))
			p.SetPollWindowForTest(50 * time.Millisecond)

			node := releasedNode()
			node.Provider = config.ProviderFirecracker
			node.Version, node.MinVersion, node.Incarnation = nodeapi.Version, nodeapi.MinVersion, "n1-1"
			node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool",
				Browsers: true, OwnAddress: nodeapi.OwnAddressUnlearned}

			if _, err := p.Register(t.Context(), node); err != nil {
				t.Fatalf("register: %v", err)
			}

			answered := make(chan nodeapi.CommandResult, 1)

			go func() {
				res, _, err := p.WorkspaceCommand(t.Context(), "n1", kind, body, WorkspaceDispatch{})
				if err != nil {
					res.Error = err.Error()
				}

				answered <- res
			}()

			waitForQueued(t, p, "n1")

			cmd, took, err := p.Poll(t.Context(), "n1", "n1-1")
			if err != nil || !took || cmd.Kind != kind {
				t.Fatalf("a process still learning its address polled %s, %t, %v; want the %s", cmd.Kind, took, err,
					kind)
			}

			if err := p.Result("n1", "n1-1", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
				t.Fatalf("result: %v", err)
			}

			if res := <-answered; !res.OK {
				t.Fatalf("the delivered %s answered %+v", kind, res)
			}
		})
	}
}

// A NODE THE PLANE REGISTERS AS RUNNING NO WORKSPACE, FOR WANT OF A HOME, IS STILL HANDED TO THE
// LEDGER WITH ITS OWN ADDRESS'S WORD (#1511): it runs sessions, which the requirement places only on
// its yes, and the ledger records the word from a host that runs them (alloc's recordedOwnAddress).
func TestANodeWithNoHomeIsRegisteredWithItsOwnAddress(t *testing.T) {
	t.Parallel()

	reg := &recordingRegistrar{}
	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(reg), WithHomes(config.HomesEFS))

	node := releasedNode()
	node.Provider = config.ProviderFirecracker
	node.Version, node.MinVersion, node.Incarnation = nodeapi.Version, nodeapi.MinVersion, "n1-1"
	node.Workspaces = &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool", Browsers: true,
		OwnAddress: nodeapi.OwnAddressRefused}

	if _, err := p.Register(t.Context(), node); err != nil {
		t.Fatalf("Register: %v", err)
	}

	reg.mu.Lock()
	got := reg.last
	reg.mu.Unlock()

	if got.RunsWorkspaces || !got.RunsBrowsers || got.OwnAddress != alloc.OwnAddressYes {
		t.Errorf("a node with no home was registered %+v, want sessions and no workspace, saying yes", got)
	}
}

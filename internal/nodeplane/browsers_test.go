package nodeplane

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

const (
	aCompute = "0123456789abcdef0123456789abcdef"
	aSession = "fedcba9876543210fedcba9876543210"
)

// aBrowserStart is a browser session's launch that should be queued: its session, an
// identity and its network every public destination refusing a deny list, the only egress a
// session has (#1469).
func aBrowserStart() nodeapi.WorkspaceCommand {
	return nodeapi.WorkspaceCommand{Compute: aCompute, Browser: &nodeapi.BrowserStart{
		Session: aSession, Identity: `{"locale":"en-US"}`, Learn: true},
		Network: &nodeapi.WorkspaceNetwork{Public: true, Deny: []string{"198.51.100.0/24"}}}
}

// BROWSER SESSIONS COUNT ONLY AT THE WIRE THAT CARRIES THEM (#1022): a capability a pairing
// below VersionBrowserSessions sends keeps the rest and runs no session.
func TestABrowserCapabilityCountsOnlyAtTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	said := &nodeapi.WorkspaceCapability{Runs: true, Builds: true, Store: "ceph:fsid/pool", Suspends: true,
		Forks: true, Browsers: true}
	// SUSPENDING ONLY FROM THE SEALED WIRE (#514), which is above both of these.
	with := *said
	with.Suspends = false
	without := with
	without.Browsers = false

	if got := negotiatedWorkspaces(said, nodeapi.VersionBrowserSessions-1); !reflect.DeepEqual(got, without) {
		t.Errorf("a capability negotiated at %d was %+v, want %+v", nodeapi.VersionBrowserSessions-1, got, without)
	}

	if got := negotiatedWorkspaces(said, nodeapi.VersionBrowserSessions); !reflect.DeepEqual(got, with) {
		t.Errorf("a capability negotiated at %d was %+v, want %+v", nodeapi.VersionBrowserSessions, got, with)
	}
}

// A BROWSER LAUNCH THAT CANNOT BE WHAT IT SAYS IS REFUSED BEFORE ANYTHING IS QUEUED, and a
// browser start on any other command is too: egress is a network of every public destination
// and nothing else, never said open (#1469), never a list, and a session has no preview port,
// no workspace and no checkout.
func TestABrowserLaunchThatIsNotOneIsRefusedBeforeAnythingIsQueued(t *testing.T) {
	t.Parallel()

	p := New(nil, "test-deployment", time.Minute)

	for name, change := range map[string]func(*nodeapi.WorkspaceCommand){
		"no browser":     func(c *nodeapi.WorkspaceCommand) { c.Browser = nil },
		"no session":     func(c *nodeapi.WorkspaceCommand) { c.Browser.Session = "" },
		"no compute":     func(c *nodeapi.WorkspaceCommand) { c.Compute = "c1" },
		"no identity":    func(c *nodeapi.WorkspaceCommand) { c.Browser.Identity = "" },
		"no network":     func(c *nodeapi.WorkspaceCommand) { c.Network = nil },
		"said open":      func(c *nodeapi.WorkspaceCommand) { c.Network, c.Browser.Open = nil, true },
		"open beside":    func(c *nodeapi.WorkspaceCommand) { c.Browser.Open = true },
		"not public":     func(c *nodeapi.WorkspaceCommand) { c.Network.Public = false },
		"a preview port": func(c *nodeapi.WorkspaceCommand) { c.Network.PreviewPorts = []uint16{3000} },
		"a preview": func(c *nodeapi.WorkspaceCommand) {
			c.Network.Previews = []nodeapi.PreviewURL{{Port: 3000, URL: "https://p.example"}}
		},
		"a workspace": func(c *nodeapi.WorkspaceCommand) { c.Workspace = aSession },
		"a checkout":  func(c *nodeapi.WorkspaceCommand) { c.Volume = "workspace-" + aSession },
	} {
		cmd := aBrowserStart()
		change(&cmd)

		if _, _, err := p.WorkspaceCommand(t.Context(), "nowhere", nodeapi.CommandBrowserLaunch, cmd,
			WorkspaceDispatch{}); err == nil {
			t.Errorf("%s: a browser launch was accepted", name)
		}
	}

	listed := aBrowserStart()
	listed.Network.Allow = []string{"example.com"}

	if _, _, err := p.WorkspaceCommand(t.Context(), "nowhere", nodeapi.CommandBrowserLaunch, listed,
		WorkspaceDispatch{}); err == nil || !strings.Contains(err.Error(), "every public destination and nothing else") {
		t.Errorf("a browser launch naming a list = %v, want it refused", err)
	}

	// A BROWSER START ON A WORKSPACE'S FIND IS NOT WHAT IT SAYS.
	find := aBrowserStart()
	if _, _, err := p.WorkspaceCommand(t.Context(), "nowhere", nodeapi.CommandWorkspaceFind, find,
		WorkspaceDispatch{}); err == nil || !strings.Contains(err.Error(), "browser session's start") {
		t.Errorf("a find carrying a browser start = %v, want it refused", err)
	}

	// AN UNKNOWN NODE IS ASKED NOTHING, and a well-formed launch says so rather than failing.
	res, _, err := p.WorkspaceCommand(t.Context(), "nowhere", nodeapi.CommandBrowserLaunch, aBrowserStart(),
		WorkspaceDispatch{})
	if err != nil || res.Workspace == nil || !res.Workspace.NotAttempted {
		t.Errorf("a well-formed launch for an unknown node answered %+v, %v, want not attempted", res, err)
	}
}

// A BROWSER LAUNCH GOES ONLY TO A PROCESS AT VersionBrowserPublic (#1469), above
// VersionBrowserSessions: one below it, which would refuse the session's network or ignore
// its start, is never handed it, and the launch says it was not delivered, whatever its
// caller's fence named; one at it takes it with its start and its network.
func TestABrowserLaunchGoesOnlyToANodeThatKnowsOne(t *testing.T) {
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
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandBrowserLaunch, aBrowserStart(),
				WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register(nodeapi.VersionBrowserPublic-1, "older")
	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
		t.Fatalf("a process below the browser sessions' wire was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") || res.Workspace == nil ||
		!res.Workspace.NotAttempted {
		t.Fatalf("the launch an older process was not handed answered %+v, want not delivered", res)
	}

	register(nodeapi.VersionBrowserPublic, "current")
	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "current")
	if err != nil || !took || cmd.Kind != nodeapi.CommandBrowserLaunch || cmd.Workspace == nil ||
		cmd.Workspace.Browser == nil || cmd.Workspace.Browser.Session != aSession || !cmd.Workspace.Browser.Learn ||
		cmd.Workspace.Network == nil || !cmd.Workspace.Network.Public ||
		!slices.Equal(cmd.Workspace.Network.Deny, aBrowserStart().Network.Deny) {
		t.Fatalf("a process at the browser sessions' wire polled %+v, %t, %v, want the launch with its start", cmd,
			took, err)
	}

	if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the delivered launch answered %+v", res)
	}
}

// A BROWSER SESSION'S STREAM IS OPENED ONLY ON A NODE THAT KNOWS ONE: below
// VersionBrowserSessions it is too old, whatever its relay channel, and the live view goes
// on the bulk channel while CDP stays on the interactive one.
func TestABrowserStreamGoesOnlyToANodeThatKnowsOneOnItsClass(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}))

	node := releasedNode()
	node.Provider = config.ProviderFirecracker
	node.Version, node.MinVersion, node.Incarnation = nodeapi.VersionBrowserSessions-1, nodeapi.MinVersion, "older"

	if _, err := p.Register(t.Context(), node); err != nil {
		t.Fatalf("register: %v", err)
	}

	for _, kind := range []nodeapi.StreamKind{nodeapi.StreamBrowserCDP, nodeapi.StreamBrowserView,
		nodeapi.StreamBrowserInput} {
		_, err := p.OpenNodeStream(t.Context(), "n1", nodeapi.StreamOpen{Kind: kind, Compute: aCompute})
		if !errors.Is(err, ErrChannelTooOld) {
			t.Errorf("a %s stream to a node below the browser sessions' wire = %v, want ErrChannelTooOld", kind, err)
		}
	}

	if got := nodeapi.StreamClass(nodeapi.StreamBrowserCDP); got != nodeapi.ChannelInteractive {
		t.Errorf("CDP is opened on the %s channel, want interactive", got)
	}

	for _, kind := range []nodeapi.StreamKind{nodeapi.StreamBrowserView, nodeapi.StreamBrowserInput} {
		if got := nodeapi.StreamClass(kind); got != nodeapi.ChannelBulk {
			t.Errorf("%s is opened on the %s channel, want bulk", kind, got)
		}
	}

	for _, kind := range []nodeapi.StreamKind{nodeapi.StreamJobTerminal, nodeapi.StreamWorkspaceTerminal,
		nodeapi.StreamWorkspacePort} {
		if got := nodeapi.StreamClass(kind); got != nodeapi.ChannelInteractive {
			t.Errorf("%s is opened on the %s channel, want interactive", kind, got)
		}
	}
}

// THE LIVE VIEW IS OPENED ON THE NODE'S BULK CHANNEL AND CDP ON ITS INTERACTIVE ONE: each
// stream reaches the channel of its class and no other.
func TestABrowserStreamIsOpenedOnTheChannelOfItsClass(t *testing.T) {
	t.Parallel()

	p := aPlaneWithNode()
	p.nodes["n1"].wireVersion = nodeapi.VersionBrowserSessions
	p.publishRegistration(p.nodes["n1"])

	// THE INTERACTIVE CHANNEL DIALLED FIRST AND TAKEN SECOND, as a node's two dials may
	// arrive: a dial judged newest across classes would refuse it.
	fast, fastSide := dialled(t, "incarnation-1")
	slow, slowSide := dialled(t, "incarnation-1")

	if !p.channels.install(t.Context(), channelKey{node: "n1", class: nodeapi.ChannelBulk}, slow,
		p.registrationOf("n1")) || !p.channels.install(t.Context(), interactive, fast, p.registrationOf("n1")) {
		t.Fatal("a channel of the node's process was refused")
	}

	for _, tc := range []struct {
		kind              nodeapi.StreamKind
		interactive, bulk int64
	}{
		{nodeapi.StreamBrowserCDP, 1, 0},
		{nodeapi.StreamBrowserView, 1, 1},
		{nodeapi.StreamBrowserInput, 1, 2},
	} {
		stream, err := p.OpenNodeStream(t.Context(), "n1", nodeapi.StreamOpen{Kind: tc.kind, Compute: aCompute})
		if err != nil {
			t.Fatalf("open a %s stream: %v", tc.kind, err)
		}

		roundTrips(t, stream, "frame")
		_ = stream.Close()

		if got, want := [2]int64{fastSide.opens.Load(), slowSide.opens.Load()}, [2]int64{tc.interactive, tc.bulk}; got != want {
			t.Errorf("after a %s stream the interactive and bulk channels were asked %v, want %v", tc.kind, got, want)
		}
	}
}

// A NODE'S BULK DIAL NEVER REFUSES ITS INTERACTIVE ONE: a process dials both from one
// numbering, side by side, so a later number on one class says nothing of the other's.
func TestABulkDialNeverRefusesAnInteractiveDialNumberedBeforeIt(t *testing.T) {
	t.Parallel()

	p := aPlaneWithNode()

	if p.claimDial("n1", "incarnation-1", nodeapi.ChannelBulk, 2) == nil {
		t.Fatal("the bulk channel's dial was refused")
	}

	if p.claimDial("n1", "incarnation-1", nodeapi.ChannelInteractive, 1) == nil {
		t.Error("the interactive dial numbered before the bulk one was refused")
	}

	if p.claimDial("n1", "incarnation-1", nodeapi.ChannelBulk, 1) != nil {
		t.Error("a bulk dial no newer than the bulk dial taken was taken")
	}
}

// A BROWSER SESSION'S STREAM IS JUDGED AGAIN FOR THE PROCESS WHOSE CHANNEL WAS CHOSEN: one
// that fell below the browser sessions' wire while its channel was admitted is too old.
func TestABrowserStreamToAProcessThatFellBelowTheWireIsRefused(t *testing.T) {
	t.Parallel()

	for _, kind := range []nodeapi.StreamKind{nodeapi.StreamBrowserCDP, nodeapi.StreamBrowserView,
		nodeapi.StreamBrowserInput} {
		p := aPlaneWithNode()
		p.nodes["n1"].wireVersion = nodeapi.VersionBrowserSessions
		p.publishRegistration(p.nodes["n1"])

		c, side := dialled(t, "incarnation-1")
		c.admit = func(context.Context) error {
			p.mu.Lock()
			p.nodes["n1"].wireVersion = nodeapi.VersionBrowserSessions - 1
			p.mu.Unlock()
			p.publishRegistration(p.nodes["n1"])

			return nil
		}
		p.channels.install(t.Context(), channelKey{node: "n1", class: nodeapi.StreamClass(kind)}, c,
			p.registrationOf("n1"))

		if _, err := p.OpenNodeStream(t.Context(), "n1", nodeapi.StreamOpen{Kind: kind, Compute: aCompute}); !errors.Is(
			err, ErrChannelTooOld) {
			t.Errorf("a %s to a process that fell below the wire answered %v, want ErrChannelTooOld", kind, err)
		}

		if n := side.opens.Load(); n != 0 {
			t.Errorf("a %s was opened on the node %d times", kind, n)
		}
	}
}

// A BROWSER LAUNCH GOES ONLY TO A PROCESS AT A SITE server.browsers.sites NAMES: one registered
// at another site, as a host whose site left the list after its session was placed, is never
// handed it, and the launch says it was not delivered; one at a named site takes it.
func TestABrowserLaunchGoesOnlyToASiteThatRunsSessions(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second), WithBrowserSites([]string{"aws"}),
		WithSites([]config.SiteConfig{{Name: "home", Store: config.SiteStoreCeph},
			{Name: "aws", Store: config.SiteStoreCeph}}))
	p.SetPollWindowForTest(50 * time.Millisecond)

	register := func(site, incarnation string) {
		t.Helper()

		node := releasedNode()
		node.Provider = config.ProviderFirecracker
		node.Version, node.MinVersion, node.Incarnation, node.Site = nodeapi.Version, nodeapi.MinVersion,
			incarnation, site

		if _, err := p.Register(t.Context(), node); err != nil {
			t.Fatalf("register at %s: %v", site, err)
		}
	}

	sendKind := func(kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand) chan nodeapi.CommandResult {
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

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandBrowserLaunch, aBrowserStart(),
				WorkspaceDispatch{})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	register("home", "at-home")
	answered := send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "at-home"); err != nil || took {
		t.Fatalf("a process at a site sessions do not run at was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "server.browsers.sites") || res.Workspace == nil ||
		!res.Workspace.NotAttempted {
		t.Fatalf("the launch a process at another site was not handed answered %+v, want not delivered", res)
	}

	// A STOP STILL GOES THERE: only a start is held to the list, so a session left there ends.
	stopped := sendKind(nodeapi.CommandWorkspaceDestroy, nodeapi.WorkspaceCommand{Compute: aCompute})

	stop, took, err := p.Poll(t.Context(), "n1", "at-home")
	if err != nil || !took || stop.Kind != nodeapi.CommandWorkspaceDestroy {
		t.Fatalf("a process at a site sessions do not run at polled %+v, %t, %v, want the stop", stop, took, err)
	}

	if err := p.Result("n1", "at-home", nodeapi.CommandResult{ID: stop.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-stopped; !res.OK {
		t.Fatalf("the delivered stop answered %+v", res)
	}

	// A REGISTRATION NAMING NO PROCESS DOES NOT MOVE THE INCUMBENT'S SITE: it keeps the process
	// at home, which a start is still not handed to.
	register("aws", "")
	answered = send()

	if cmd, took, err := p.Poll(t.Context(), "n1", "at-home"); err != nil || took {
		t.Fatalf("the process at home was handed %s, %t, %v after a registration naming no process said aws",
			cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !res.Workspace.NotAttempted {
		t.Fatalf("the launch after a nameless registration answered %+v, want not delivered", res)
	}

	register("aws", "at-aws")
	answered = send()

	cmd, took, err := p.Poll(t.Context(), "n1", "at-aws")
	if err != nil || !took || cmd.Kind != nodeapi.CommandBrowserLaunch {
		t.Fatalf("a process at a site sessions run at polled %+v, %t, %v, want the launch", cmd, took, err)
	}

	if err := p.Result("n1", "at-aws", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK {
		t.Fatalf("the delivered launch answered %+v", res)
	}
}

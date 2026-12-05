package nodeplane

import (
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
)

// aProbeBody is a probe of the test session, bounded by within.
func aProbeBody(within time.Duration) nodeapi.WorkspaceCommand {
	return nodeapi.WorkspaceCommand{Compute: aCompute, Browser: &nodeapi.BrowserStart{Session: aSession,
		Launch: "launch-1", Probe: &nodeapi.BrowserProbe{URL: "https://example.com/account", SignedIn: "#account",
			SignedOut: "form#login", Within: within.Milliseconds()}}}
}

// probePlane is a plane with one Firecracker node registered at version, and a clock a
// test moves.
func probePlane(t *testing.T, version int) (*Plane, func() time.Time, func(time.Duration)) {
	t.Helper()

	var mu sync.Mutex

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()

		now = now.Add(d)
	}

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}),
		WithCommandTimeout(5*time.Second), WithClock(clock))
	p.SetPollWindowForTest(50 * time.Millisecond)

	node := releasedNode()
	node.Provider = config.ProviderFirecracker
	node.Version, node.MinVersion, node.Incarnation = version, nodeapi.MinVersion, "current"

	if _, err := p.Register(t.Context(), node); err != nil {
		t.Fatalf("register at %d: %v", version, err)
	}

	return p, clock, advance
}

// sendProbe queues a probe to n1 and answers its result when it comes.
func sendProbe(t *testing.T, p *Plane, body nodeapi.WorkspaceCommand, fence WorkspaceDispatch,
) chan nodeapi.CommandResult {
	t.Helper()

	answered := make(chan nodeapi.CommandResult, 1)

	go func() {
		res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandBrowserProbe, body, fence)
		if err != nil {
			res.Error = err.Error()
		}

		answered <- res
	}()

	waitForQueued(t, p, "n1")

	return answered
}

// A SIGNED-IN PROBE GOES ONLY TO A PROCESS AT VersionBrowserProbe (#1032): one below it is
// never handed one, and the probe says it was not delivered; one at it takes the probe whole.
func TestAProbeGoesOnlyToANodeThatRunsOne(t *testing.T) {
	t.Parallel()

	older, _, _ := probePlane(t, nodeapi.VersionBrowserProbe-1)
	answered := sendProbe(t, older, aProbeBody(30*time.Second), WorkspaceDispatch{})

	if cmd, took, err := older.Poll(t.Context(), "n1", "current"); err != nil || took {
		t.Fatalf("a process below the probe's wire was handed %s, %t, %v", cmd.Kind, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") || res.Workspace == nil ||
		!res.Workspace.NotAttempted {
		t.Fatalf("the probe an older process was not handed answered %+v, want not delivered", res)
	}

	current, _, _ := probePlane(t, nodeapi.VersionBrowserProbe)
	answered = sendProbe(t, current, aProbeBody(30*time.Second), WorkspaceDispatch{})

	cmd, took, err := current.Poll(t.Context(), "n1", "current")
	if err != nil || !took || cmd.Kind != nodeapi.CommandBrowserProbe || cmd.Workspace.Browser.Probe == nil ||
		*cmd.Workspace.Browser.Probe != *aProbeBody(30 * time.Second).Browser.Probe {
		t.Fatalf("a process at the probe's wire polled %+v, %t, %v, want the probe", cmd, took, err)
	}

	if err := current.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true,
		Workspace: &nodeapi.WorkspaceResult{Probed: &nodeapi.BrowserProbed{Answer: "signed_in"}}}); err != nil {
		t.Fatalf("result: %v", err)
	}

	if res := <-answered; !res.OK || res.Workspace == nil || res.Workspace.Probed == nil ||
		res.Workspace.Probed.Answer != "signed_in" {
		t.Fatalf("the delivered probe answered %+v", res)
	}
}

// A PROBE THAT IS NOT ONE IS REFUSED BEFORE IT IS QUEUED: one naming no probe, one that
// says what a start or a save says, one the engine's grammar refuses, and a probe riding
// any other command.
func TestAProbeThatIsNotOneIsRefusedBeforeItIsQueued(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}))

	with := func(change func(*nodeapi.BrowserStart)) nodeapi.WorkspaceCommand {
		b := aProbeBody(30 * time.Second)
		change(b.Browser)

		return b
	}

	launchWithProbe := aBrowserStart()
	launchWithProbe.Browser.Probe = aProbeBody(30 * time.Second).Browser.Probe

	for name, c := range map[string]struct {
		kind nodeapi.CommandKind
		body nodeapi.WorkspaceCommand
		want string
	}{
		"no probe":          {nodeapi.CommandBrowserProbe, with(func(b *nodeapi.BrowserStart) { b.Probe = nil }), "names none"},
		"an identity":       {nodeapi.CommandBrowserProbe, with(func(b *nodeapi.BrowserStart) { b.Identity = `{}` }), "alone"},
		"a save's bound":    {nodeapi.CommandBrowserProbe, with(func(b *nodeapi.BrowserStart) { b.SaveWithin = 5 }), "alone"},
		"no session":        {nodeapi.CommandBrowserProbe, with(func(b *nodeapi.BrowserStart) { b.Session = "" }), "by their ids"},
		"an ftp URL":        {nodeapi.CommandBrowserProbe, with(func(b *nodeapi.BrowserStart) { b.Probe.URL = "ftp://x/" }), "not a signed-in probe"},
		"no bound":          {nodeapi.CommandBrowserProbe, with(func(b *nodeapi.BrowserStart) { b.Probe.Within = 0 }), "not a signed-in probe"},
		"a launch probing":  {nodeapi.CommandBrowserLaunch, launchWithProbe, "only a browser_probe does"},
		"a save probing":    {nodeapi.CommandBrowserSave, with(func(*nodeapi.BrowserStart) {}), "only a browser_probe does"},
		"a destroy probing": {nodeapi.CommandWorkspaceDestroy, with(func(*nodeapi.BrowserStart) {}), "only a browser_probe does"},
	} {
		_, _, err := p.WorkspaceCommand(t.Context(), "n1", c.kind, c.body, WorkspaceDispatch{})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want it refused before it is queued, naming %q", name, err, c.want)
		}
	}
}

// A PROBE IS GIVEN NO MORE THAN THE TIME LEFT TO ITS BOUND WHEN IT IS TAKEN: one that waited
// is cut to what remains, and one taken with less than the shortest probe left is not
// handed over.
func TestAProbeIsGivenNoMoreThanTheTimeLeftWhenItIsTaken(t *testing.T) {
	t.Parallel()

	p, clock, advance := probePlane(t, nodeapi.VersionBrowserProbe)

	// QUEUED WITH 40 SECONDS TO ITS PLANE'S BOUND, THEN TAKEN 25 SECONDS LATER: its 30-second
	// probe is cut to the 15 seconds left.
	answered := sendProbe(t, p, aProbeBody(30*time.Second), WorkspaceDispatch{ProbeBy: clock().Add(40 * time.Second)})
	advance(25 * time.Second)

	cmd, took, err := p.Poll(t.Context(), "n1", "current")
	if err != nil || !took || cmd.Workspace.Browser.Probe.Within != (15*time.Second).Milliseconds() {
		t.Fatalf("a probe taken with 15s left was handed %+v, %t, %v; want 15s", cmd.Workspace.Browser.Probe, took, err)
	}

	if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	<-answered

	// A BOUND WITH ROOM TO SPARE LEAVES THE PROBE'S OWN.
	answered = sendProbe(t, p, aProbeBody(30*time.Second), WorkspaceDispatch{ProbeBy: clock().Add(time.Hour)})

	cmd, took, err = p.Poll(t.Context(), "n1", "current")
	if err != nil || !took || cmd.Workspace.Browser.Probe.Within != (30*time.Second).Milliseconds() {
		t.Fatalf("a probe with room to spare was handed %+v, %t, %v; want its own 30s", cmd.Workspace.Browser.Probe,
			took, err)
	}

	if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	<-answered

	// TAKEN WITH LESS THAN A SECOND LEFT: never handed over.
	answered = sendProbe(t, p, aProbeBody(30*time.Second), WorkspaceDispatch{ProbeBy: clock().Add(10 * time.Second)})
	advance(9*time.Second + 500*time.Millisecond)

	if cmd, took, err := p.Poll(t.Context(), "n1", "current"); err != nil || took {
		t.Fatalf("a probe with half a second left was handed over: %+v, %t, %v", cmd.Workspace, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "bound passed") {
		t.Fatalf("a probe past its bound answered %+v, want not delivered", res)
	}
}

// THE WIRE'S LEAST BOUND ON A PROBE IS THE ENGINE'S: a node gives a probe left with less no
// run, and the engine refuses one given less, so the two say the same.
func TestTheWiresLeastProbeIsTheEngines(t *testing.T) {
	t.Parallel()

	if nodeapi.MinBrowserProbeWithin != guestbrowser.MinProbeWithin.Milliseconds() {
		t.Errorf("the wire's least probe is %d ms, the engine's %s", nodeapi.MinBrowserProbeWithin,
			guestbrowser.MinProbeWithin)
	}
}

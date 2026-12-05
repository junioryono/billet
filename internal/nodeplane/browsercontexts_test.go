package nodeplane

import (
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// aProfile is a context's profile a start restores.
func aProfile() *nodeapi.BrowserProfile {
	return &nodeapi.BrowserProfile{Size: 42, Digest: strings.Repeat("a", 64)}
}

// A CONTEXT'S SAVE, AND A START THAT RESTORES A PROFILE, GO ONLY TO A PROCESS AT
// VersionBrowserContexts (#1023): one below it would stop the browser without saving, or
// start it fresh with the profile ignored, so it is never handed either, and each says it
// was not delivered; one at it takes each whole. A start goes only to a process at
// VersionBrowserPublic too (#1469), which is above it.
func TestAContextsCommandsGoOnlyToANodeThatKnowsContexts(t *testing.T) {
	t.Parallel()

	save := nodeapi.WorkspaceCommand{Compute: aCompute, Browser: &nodeapi.BrowserStart{Session: aSession,
		Launch: "launch-1"}}
	restore := aBrowserStart()
	restore.Browser.Profile = aProfile()

	for name, c := range map[string]struct {
		kind  nodeapi.CommandKind
		body  nodeapi.WorkspaceCommand
		floor int
	}{
		"a save": {nodeapi.CommandBrowserSave, save, nodeapi.VersionBrowserContexts},
		"a start with a profile": {nodeapi.CommandBrowserLaunch, restore,
			max(nodeapi.VersionBrowserContexts, nodeapi.VersionBrowserPublic)},
	} {
		t.Run(name, func(t *testing.T) {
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
					res, _, err := p.WorkspaceCommand(t.Context(), "n1", c.kind, c.body, WorkspaceDispatch{})
					if err != nil {
						res.Error = err.Error()
					}

					answered <- res
				}()

				waitForQueued(t, p, "n1")

				return answered
			}

			register(c.floor-1, "older")
			answered := send()

			if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
				t.Fatalf("a process below the contexts' wire was handed %s, %t, %v", cmd.Kind, took, err)
			}

			if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") ||
				res.Workspace == nil || !res.Workspace.NotAttempted {
				t.Fatalf("the command an older process was not handed answered %+v, want not delivered", res)
			}

			register(c.floor, "current")
			answered = send()

			cmd, took, err := p.Poll(t.Context(), "n1", "current")
			if err != nil || !took || cmd.Kind != c.kind || cmd.Workspace == nil || cmd.Workspace.Browser == nil ||
				cmd.Workspace.Browser.Session != aSession {
				t.Fatalf("a process at the contexts' wire polled %+v, %t, %v, want the command", cmd, took, err)
			}

			if want := c.body.Browser.Profile; want != nil && (cmd.Workspace.Browser.Profile == nil ||
				*cmd.Workspace.Browser.Profile != *want) {
				t.Errorf("the start was handed profile %+v, want %+v", cmd.Workspace.Browser.Profile, want)
			}

			if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
				t.Fatalf("result: %v", err)
			}

			if res := <-answered; !res.OK {
				t.Fatalf("the delivered command answered %+v", res)
			}
		})
	}
}

// A SAVE NAMES ITS SESSION AND ITS LAUNCH ALONE, AND A LAUNCH NAMES NO LAUNCH: each body
// that says what the other does is refused before anything is queued.
func TestASaveOrALaunchThatSaysTheOthersWordsIsRefused(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}))

	launchWith := func(change func(*nodeapi.BrowserStart)) nodeapi.WorkspaceCommand {
		b := aBrowserStart()
		change(b.Browser)

		return b
	}

	for name, c := range map[string]struct {
		kind nodeapi.CommandKind
		body nodeapi.WorkspaceCommand
		want string
	}{
		"a save with an identity": {nodeapi.CommandBrowserSave, nodeapi.WorkspaceCommand{Compute: aCompute,
			Browser: &nodeapi.BrowserStart{Session: aSession, Identity: `{"locale":"en-US"}`}}, "its launch alone"},
		"a save with a profile": {nodeapi.CommandBrowserSave, nodeapi.WorkspaceCommand{Compute: aCompute,
			Browser: &nodeapi.BrowserStart{Session: aSession, Profile: aProfile()}}, "its launch alone"},
		"a save naming no session": {nodeapi.CommandBrowserSave, nodeapi.WorkspaceCommand{Compute: aCompute,
			Browser: &nodeapi.BrowserStart{}}, "by their ids"},
		"a save with no time left": {nodeapi.CommandBrowserSave, nodeapi.WorkspaceCommand{Compute: aCompute,
			Browser: &nodeapi.BrowserStart{Session: aSession, SaveWithin: -1}}, "no time left"},
		"a save with a network": {nodeapi.CommandBrowserSave, nodeapi.WorkspaceCommand{Compute: aCompute,
			Browser: &nodeapi.BrowserStart{Session: aSession, Launch: "launch-1"},
			Network: &nodeapi.WorkspaceNetwork{Public: true}}, "its launch alone"},
		"a launch naming a launch": {nodeapi.CommandBrowserLaunch,
			launchWith(func(b *nodeapi.BrowserStart) { b.Launch = "launch-1" }), "only a save carries"},
		"a launch with a save's bound": {nodeapi.CommandBrowserLaunch,
			launchWith(func(b *nodeapi.BrowserStart) { b.SaveWithin = 1000 }), "only a save carries"},
	} {
		_, _, err := p.WorkspaceCommand(t.Context(), "n1", c.kind, c.body, WorkspaceDispatch{})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want it refused before it is queued, naming %q", name, err, c.want)
		}
	}
}

// A CONTEXT'S PROFILE STREAM IS OPENED ONLY ON A NODE AT VersionBrowserContexts, on its bulk
// channel: one at the browser sessions' wire knows a session and not its profile.
func TestAProfileStreamGoesOnlyToANodeThatKnowsContexts(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(&recordingRegistrar{}))

	node := releasedNode()
	node.Provider = config.ProviderFirecracker
	node.Version, node.MinVersion, node.Incarnation = nodeapi.VersionBrowserContexts-1, nodeapi.MinVersion, "older"

	if _, err := p.Register(t.Context(), node); err != nil {
		t.Fatalf("register: %v", err)
	}

	_, err := p.OpenNodeStream(t.Context(), "n1", nodeapi.StreamOpen{Kind: nodeapi.StreamBrowserProfile,
		Compute: aCompute, Session: aSession, Profile: &nodeapi.ProfileTransfer{Direction: nodeapi.ProfileSave}})
	if !errors.Is(err, ErrChannelTooOld) {
		t.Errorf("a profile stream to a node below the contexts' wire = %v, want ErrChannelTooOld", err)
	}

	if got := minStreamWire(nodeapi.StreamBrowserProfile); got != nodeapi.VersionBrowserContexts {
		t.Errorf("a profile stream needs wire %d, want %d", got, nodeapi.VersionBrowserContexts)
	}

	if got := nodeapi.StreamClass(nodeapi.StreamBrowserProfile); got != nodeapi.ChannelBulk {
		t.Errorf("a profile is carried on the %s channel, want bulk", got)
	}
}

// A SAVE IS GIVEN THE TIME LEFT TO ITS BOUND WHEN IT IS TAKEN, NOT WHEN IT WAS QUEUED: one
// that waited is handed what remains, and one taken past its bound is not handed over.
func TestASaveIsGivenTheTimeLeftWhenItIsTaken(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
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
	node.Version, node.MinVersion, node.Incarnation = nodeapi.VersionBrowserContexts, nodeapi.MinVersion, "current"

	if _, err := p.Register(t.Context(), node); err != nil {
		t.Fatalf("register: %v", err)
	}

	save := nodeapi.WorkspaceCommand{Compute: aCompute, Browser: &nodeapi.BrowserStart{Session: aSession,
		Launch: "launch-1", SaveWithin: (2 * time.Minute).Milliseconds()}}

	send := func() chan nodeapi.CommandResult {
		answered := make(chan nodeapi.CommandResult, 1)
		bound := clock().Add(2 * time.Minute)

		go func() {
			res, _, err := p.WorkspaceCommand(t.Context(), "n1", nodeapi.CommandBrowserSave, save,
				WorkspaceDispatch{SaveBy: bound})
			if err != nil {
				res.Error = err.Error()
			}

			answered <- res
		}()

		waitForQueued(t, p, "n1")

		return answered
	}

	// QUEUED, THEN TAKEN 90 SECONDS LATER: 30 seconds are left.
	answered := send()
	advance(90 * time.Second)

	cmd, took, err := p.Poll(t.Context(), "n1", "current")
	if err != nil || !took || cmd.Workspace == nil || cmd.Workspace.Browser == nil ||
		cmd.Workspace.Browser.SaveWithin != (30*time.Second).Milliseconds() {
		t.Fatalf("a save taken 90s into its 2m bound was handed %+v, %t, %v; want 30s left", cmd.Workspace, took, err)
	}

	if err := p.Result("n1", "current", nodeapi.CommandResult{ID: cmd.ID, OK: true}); err != nil {
		t.Fatalf("result: %v", err)
	}

	<-answered

	// QUEUED, THEN TAKEN PAST ITS BOUND: never handed over.
	answered = send()
	advance(2*time.Minute + time.Second)

	if cmd, took, err := p.Poll(t.Context(), "n1", "current"); err != nil || took {
		t.Fatalf("a save past its bound was handed over: %+v, %t, %v", cmd.Workspace, took, err)
	}

	if res := <-answered; res.OK || !strings.Contains(res.Error, "bound passed") || res.Workspace == nil ||
		!res.Workspace.NotAttempted {
		t.Errorf("a save past its bound answered %+v, want not delivered", res)
	}
}

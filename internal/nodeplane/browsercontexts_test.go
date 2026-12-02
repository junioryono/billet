package nodeplane

import (
	"errors"
	"log/slog"
	"strings"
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
// was not delivered; one at it takes each whole.
func TestAContextsCommandsGoOnlyToANodeThatKnowsContexts(t *testing.T) {
	t.Parallel()

	save := nodeapi.WorkspaceCommand{Compute: aCompute, Browser: &nodeapi.BrowserStart{Session: aSession,
		Launch: "launch-1"}}
	restore := aBrowserStart()
	restore.Browser.Profile = aProfile()

	for name, c := range map[string]struct {
		kind nodeapi.CommandKind
		body nodeapi.WorkspaceCommand
	}{
		"a save":                 {nodeapi.CommandBrowserSave, save},
		"a start with a profile": {nodeapi.CommandBrowserLaunch, restore},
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

			register(nodeapi.VersionBrowserContexts-1, "older")
			answered := send()

			if cmd, took, err := p.Poll(t.Context(), "n1", "older"); err != nil || took {
				t.Fatalf("a process below the contexts' wire was handed %s, %t, %v", cmd.Kind, took, err)
			}

			if res := <-answered; res.OK || !strings.Contains(res.Error, "was not delivered") ||
				res.Workspace == nil || !res.Workspace.NotAttempted {
				t.Fatalf("the command an older process was not handed answered %+v, want not delivered", res)
			}

			register(nodeapi.VersionBrowserContexts, "current")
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

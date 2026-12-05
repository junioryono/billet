package node

import (
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/guestbrowser"
	"github.com/junioryono/billet/internal/nodeapi"
)

// probeOf is a probe of launch's session.
func probeOf(launch nodeapi.WorkspaceCommand, within int64) nodeapi.WorkspaceCommand {
	return nodeapi.WorkspaceCommand{Compute: launch.Compute, Provider: launch.Provider,
		Browser: &nodeapi.BrowserStart{Session: launch.Browser.Session, Probe: &nodeapi.BrowserProbe{
			URL: "https://example.com/account", SignedIn: "#account", SignedOut: "form#login", Within: within,
		}}}
}

// A PROBE ASKS THE SESSION'S RUNNING BROWSER AND ANSWERS WHAT ITS ENGINE FOUND (#1032): the
// engine is asked the probe whole, of the launch the session runs, and its answer comes
// back as it gave it; an engine older than the probe is answered unknown, not offered,
// which no asking again changes, and never an error the plane would spend a session on.
func TestAProbeAsksTheRunningBrowserAndAnswersWhatItFound(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{probed: guestbrowser.ProbeAnswer{Result: guestbrowser.ProbeSignedOut}}
	r, launch := profilingRunner(t, newBrowsingHost(t, engine))

	started := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false)
	if !started.OK {
		t.Fatalf("the launch failed: %s", started.Error)
	}

	res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserProbe, probeOf(launch, 30_000), false)
	if !res.OK || res.Workspace.Probed == nil || *res.Workspace.Probed != (nodeapi.BrowserProbed{Answer: "signed_out"}) {
		t.Fatalf("the probe answered %+v (%s), want signed_out", res.Workspace.Probed, res.Error)
	}

	engine.mu.Lock()
	probes, of := engine.probes, engine.probedOf
	engine.mu.Unlock()

	want := guestbrowser.Probe{URL: "https://example.com/account", SignedIn: "#account", SignedOut: "form#login",
		Within: 30 * time.Second}

	if len(probes) != 1 || probes[0] != want || of[0] != started.Workspace.Browser.Launch {
		t.Fatalf("the engine was asked %+v of %v, want %+v of %s", probes, of, want, started.Workspace.Browser.Launch)
	}

	engine.mu.Lock()
	engine.probeErr = guestbrowser.ErrRequestInvalid
	engine.mu.Unlock()

	old := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserProbe, probeOf(launch, 30_000), false)
	if !old.OK || old.Workspace.Probed == nil ||
		*old.Workspace.Probed != (nodeapi.BrowserProbed{Answer: "unknown", Reason: nodeapi.ProbeNotOffered}) {
		t.Errorf("an engine older than the probe answered %+v (%s), want unknown, not offered", old.Workspace.Probed,
			old.Error)
	}

	engine.mu.Lock()
	engine.probeErr = guestbrowser.ErrNotRunning
	engine.mu.Unlock()

	if gone := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserProbe, probeOf(launch, 30_000), false); gone.OK ||
		gone.Workspace.Probed != nil {
		t.Errorf("a probe of a browser that no longer runs answered %+v, want an error", gone.Workspace.Probed)
	}
}

// A PROBE THAT IS NOT ONE IS ASKED OF NO ENGINE: one whose bound was spent while it waited,
// one the engine's grammar refuses, and a probe riding a save, which is not what it says.
func TestAProbeThatIsNotOneReachesNoEngine(t *testing.T) {
	t.Parallel()

	engine := &fakeEngine{probed: guestbrowser.ProbeAnswer{Result: guestbrowser.ProbeSignedIn}}
	r, launch := profilingRunner(t, newBrowsingHost(t, engine))

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserLaunch, launch, false); !res.OK {
		t.Fatalf("the launch failed: %s", res.Error)
	}

	// A BOUND UNDER THE ENGINE'S LEAST, a spent one included, is refused before any page opens.
	for _, within := range []int64{-1, 9_999} {
		short := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserProbe, probeOf(launch, within), false)
		if short.OK || !strings.Contains(short.Error, "it is bounded by 10s") {
			t.Errorf("a probe bounded by %d ms answered %+v (%s), want refused", within, short.Workspace.Probed,
				short.Error)
		}
	}

	invalid := probeOf(launch, 30_000)
	invalid.Browser.Probe.URL = "ftp://example.com/"

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserProbe, invalid, false); res.OK {
		t.Errorf("a probe of an ftp URL answered %+v", res.Workspace.Probed)
	}

	riding := saveOf(launch)
	riding.Browser.Probe = probeOf(launch, 30_000).Browser.Probe

	if res := r.WorkspaceCommand(t.Context(), nodeapi.CommandBrowserSave, riding, false); res.OK ||
		!strings.Contains(res.Error, "only a browser probe does") {
		t.Errorf("a save carrying a probe answered %q, want refused", res.Error)
	}

	engine.mu.Lock()
	defer engine.mu.Unlock()

	if len(engine.probes) != 0 || len(engine.stopped) != 0 {
		t.Errorf("the engine was asked %d probes and %d stops, want none", len(engine.probes), len(engine.stopped))
	}
}

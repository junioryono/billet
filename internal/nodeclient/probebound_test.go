package nodeclient

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
)

// aProbe is a probe command of a session, bounded by within milliseconds.
func aProbe(within int64) nodeapi.Command {
	return nodeapi.Command{ID: "p1", Kind: nodeapi.CommandBrowserProbe, Workspace: &nodeapi.WorkspaceCommand{
		Compute: strings.Repeat("a", 32), Browser: &nodeapi.BrowserStart{Session: strings.Repeat("b", 32),
			Probe: &nodeapi.BrowserProbe{URL: "https://example.com/", SignedIn: "#a", SignedOut: "#b", Within: within}},
	}}
}

// A SIGNED-IN PROBE GOES ONLY ON THE WIRE THAT CARRIES IT (#1032): from a pairing below
// VersionBrowserProbe it is refused by name and never reaches the runtime, and at it, it
// does.
func TestAProbeGoesOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	older := &workspaceCompute{}
	if res := execute(t.Context(), older, aProbe(30_000), false, nodeapi.VersionBrowserProbe-1); res.OK ||
		!strings.Contains(res.Error, fmt.Sprintf("needs protocol %d", nodeapi.VersionBrowserProbe)) ||
		len(older.asked) != 0 {
		t.Errorf("on wire %d a probe answered %+v after asking the runtime %v", nodeapi.VersionBrowserProbe-1, res,
			older.asked)
	}

	current := &workspaceCompute{}
	if res := execute(t.Context(), current, aProbe(30_000), false, nodeapi.VersionBrowserProbe); !res.OK ||
		len(current.asked) != 1 {
		t.Errorf("on wire %d a probe answered %+v after asking the runtime %v", nodeapi.VersionBrowserProbe, res,
			current.asked)
	}
}

// A PROBE THAT WAITED BEHIND THE NODE'S OTHER COMMANDS RUNS WITH WHAT IS LEFT OF ITS BOUND,
// and one whose bound was spent while it waited reaches its runtime spent, which opens no
// page; no other command is touched.
func TestAProbeThatWaitedRunsWithWhatIsLeftOfItsBound(t *testing.T) {
	t.Parallel()

	left := probeLeft(aProbe(30_000), 10*time.Second)
	if got := left.Workspace.Browser.Probe.Within; got != 20_000 {
		t.Errorf("a probe that waited 10s of its 30s has %d ms left, want 20000", got)
	}

	if spent := probeLeft(aProbe(30_000), 31*time.Second); spent.Workspace.Browser.Probe.Within != -1 {
		t.Errorf("a probe that waited past its bound has %d ms, want -1 (spent)",
			spent.Workspace.Browser.Probe.Within)
	}

	// THE COMMAND QUEUED IS NOT CHANGED UNDER ITS QUEUE: the bound is cut on a copy.
	orig := aProbe(30_000)
	_ = probeLeft(orig, 10*time.Second)

	if orig.Workspace.Browser.Probe.Within != 30_000 {
		t.Errorf("probeLeft changed the command it was given: %d", orig.Workspace.Browser.Probe.Within)
	}

	save := nodeapi.Command{Kind: nodeapi.CommandBrowserSave, Workspace: &nodeapi.WorkspaceCommand{
		Browser: &nodeapi.BrowserStart{SaveWithin: 5000}}}
	if got := probeLeft(save, time.Hour); got.Workspace.Browser.SaveWithin != 5000 {
		t.Errorf("probeLeft touched a save: %+v", got.Workspace.Browser)
	}
}

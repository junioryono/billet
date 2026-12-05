package nodeclient

import (
	"fmt"
	"strings"
	"testing"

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

package nodeclient

import (
	"fmt"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
)

// A PROBE OF THE EFS HOMES IS TAKEN ONLY ON THE WIRE THAT CARRIES IT (#1184): from a pairing
// that negotiated below VersionHomesProbe it is refused by name and never reaches the
// runtime, and at it, it does.
func TestAHomesProbeIsTakenOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "p1", Kind: nodeapi.CommandHomesProbe,
		Workspace: &nodeapi.WorkspaceCommand{HomeProbe: &nodeapi.HomeProbe{}}}

	older := &workspaceCompute{}
	if res := execute(t.Context(), older, cmd, false, nodeapi.VersionHomesProbe-1); res.OK ||
		!strings.Contains(res.Error, fmt.Sprintf("needs protocol %d", nodeapi.VersionHomesProbe)) ||
		len(older.asked) != 0 {
		t.Errorf("a probe on wire %d answered %+v after asking the runtime %v", nodeapi.VersionHomesProbe-1, res,
			older.asked)
	}

	current := &workspaceCompute{}
	if res := execute(t.Context(), current, cmd, false, nodeapi.VersionHomesProbe); !res.OK ||
		len(current.asked) != 1 {
		t.Errorf("a probe on wire %d answered %+v after asking the runtime %v", nodeapi.VersionHomesProbe, res,
			current.asked)
	}
}

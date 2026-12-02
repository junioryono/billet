package nodeclient

import (
	"fmt"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
)

// A CLONE, AND THE QUESTION OF WHAT BECAME OF ONE, ARE TAKEN ONLY ON THE WIRE THAT CARRIES
// THEM (#1150): from a pairing that negotiated below VersionWorkspaceClone each is refused
// by name and never reaches the runtime, and at it each does.
func TestACloneIsTakenOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("a", 32)

	for name, cmd := range map[string]nodeapi.Command{
		"a launch carrying a clone": {ID: "l1", Kind: nodeapi.CommandWorkspaceLaunch,
			Workspace: &nodeapi.WorkspaceCommand{Compute: compute, Clone: &nodeapi.WorkspaceClone{Ref: "main"}}},
		"a question of a clone": {ID: "q1", Kind: nodeapi.CommandWorkspaceClone,
			Workspace: &nodeapi.WorkspaceCommand{Compute: compute}},
	} {
		older := &workspaceCompute{}
		if res := execute(t.Context(), older, cmd, false, nodeapi.VersionWorkspaceClone-1); res.OK ||
			!strings.Contains(res.Error, fmt.Sprintf("needs protocol %d", nodeapi.VersionWorkspaceClone)) ||
			len(older.asked) != 0 {
			t.Errorf("%s on wire %d answered %+v after asking the runtime %v", name,
				nodeapi.VersionWorkspaceClone-1, res, older.asked)
		}

		current := &workspaceCompute{}
		if res := execute(t.Context(), current, cmd, false, nodeapi.VersionWorkspaceClone); !res.OK ||
			len(current.asked) != 1 {
			t.Errorf("%s on wire %d answered %+v after asking the runtime %v", name, nodeapi.VersionWorkspaceClone,
				res, current.asked)
		}
	}
}

package nodeclient

import (
	"context"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
)

// settlingCompute answers a destroy whose guest did not settle its home, and a removal whose
// agent could not be started again.
type settlingCompute struct{ workspaceCompute }

func (*settlingCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Stopped: true,
		HomeUnsettled: "agent", HomeSettled: true, AgentRestarted: true, AgentNotRestarted: true}}
}

// WHAT BECAME OF A HOME'S SETTLEMENT IS SAID ONLY ON THE WIRE THAT CARRIES IT (#1316): a
// plane below it would refuse the whole answer, so the answer leaves it out and keeps the
// rest; at it, the reason and the agent's restart are there.
func TestAHomesSettlementIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "d1", Kind: nodeapi.CommandWorkspaceDestroy,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	older := execute(t.Context(), &settlingCompute{}, cmd, false, nodeapi.VersionHomeSettle-1)
	if older.Workspace == nil || !older.Workspace.Stopped || older.Workspace.HomeUnsettled != "" ||
		older.Workspace.HomeSettled || older.Workspace.AgentRestarted || older.Workspace.AgentNotRestarted {
		t.Errorf("on wire %d the answer is %+v, want it stopped and saying nothing of the home",
			nodeapi.VersionHomeSettle-1, older.Workspace)
	}

	current := execute(t.Context(), &settlingCompute{}, cmd, false, nodeapi.VersionHomeSettle)
	if current.Workspace == nil || current.Workspace.HomeUnsettled != "agent" || !current.Workspace.HomeSettled ||
		!current.Workspace.AgentRestarted || !current.Workspace.AgentNotRestarted {
		t.Errorf("on wire %d the answer is %+v, want its home unsettled for the agent and the agent not restarted",
			nodeapi.VersionHomeSettle, current.Workspace)
	}
}

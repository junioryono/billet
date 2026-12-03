package nodeclient

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/nodeapi"
)

// refusingCompute answers every workspace command as a fork refused for good.
type refusingCompute struct{ workspaceCompute }

func (r *refusingCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{Error: "the fork cannot be made",
		Workspace: &nodeapi.WorkspaceResult{ForkRefused: nodeapi.ForkNotSameOwner}}
}

// A FORK REFUSED FOR GOOD SAYS WHY ONLY ON THE WIRE THAT CARRIES IT (#1150): a plane below
// it would refuse the whole answer, so it is given the error alone, which it asks again;
// at it, the reason.
func TestAForkRefusalIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "f1", Kind: nodeapi.CommandWorkspaceFork,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	for wire, want := range map[int]nodeapi.ForkRefusal{
		nodeapi.VersionForkRefusals - 1: "", nodeapi.VersionForkRefusals: nodeapi.ForkNotSameOwner,
	} {
		res := execute(t.Context(), &refusingCompute{}, cmd, false, wire)
		if res.OK || res.Error == "" || res.Workspace == nil || res.Workspace.ForkRefused != want {
			t.Errorf("a refused fork on wire %d answered %+v (%s), want refused for %q", wire, res.Workspace,
				res.Error, want)
		}
	}
}

// unheldCompute answers every workspace command done, its guest holding no token.
type unheldCompute struct {
	workspaceCompute

	// failed is an error the answer carries beside it.
	failed string
}

func (u *unheldCompute) WorkspaceCommand(context.Context, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	bool,
) nodeapi.CommandResult {
	return nodeapi.CommandResult{OK: u.failed == "", Error: u.failed,
		Workspace: &nodeapi.WorkspaceResult{TokenUnsupported: true}}
}

// A GUEST THAT HOLDS NO TOKEN IS SAID SO ONLY ON THE WIRE THAT CARRIES IT (#1191): a plane
// below it would refuse the whole answer, so it is answered as the error it is, which that
// plane reads as could-not-tell; at it, done and unsupported.
func TestAnUnheldTokenIsSaidOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "d1", Kind: nodeapi.CommandWorkspaceDeliver,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	below := execute(t.Context(), &unheldCompute{}, cmd, false, nodeapi.VersionTokenReceiver-1)
	if below.OK || !strings.Contains(below.Error, "golden built again") || below.Workspace == nil ||
		below.Workspace.TokenUnsupported {
		t.Errorf("below the receiver's wire answered %+v (%s), want the error alone", below.Workspace, below.Error)
	}

	// AN ERROR THE ANSWER ALREADY CARRIES IS KEPT, the token's beside it.
	failed := execute(t.Context(), &unheldCompute{failed: "the set could not be handed over"}, cmd, false,
		nodeapi.VersionTokenReceiver-1)
	if failed.OK || !strings.HasPrefix(failed.Error, "the set could not be handed over; and ") ||
		!strings.Contains(failed.Error, "golden built again") {
		t.Errorf("below the receiver's wire an answer carrying an error answered %q, want both", failed.Error)
	}

	at := execute(t.Context(), &unheldCompute{}, cmd, false, nodeapi.VersionTokenReceiver)
	if !at.OK || at.Workspace == nil || !at.Workspace.TokenUnsupported {
		t.Errorf("at the receiver's wire answered %+v (%s), want done and unsupported", at.Workspace, at.Error)
	}
}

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

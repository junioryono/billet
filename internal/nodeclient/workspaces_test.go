package nodeclient

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
)

// workspaceCompute is a node runtime that runs workspaces and records what it was
// asked; every other method is the nil Compute's, which these commands never reach.
type workspaceCompute struct {
	Compute

	asked    []nodeapi.CommandKind
	draining []bool
	ctxs     []context.Context
}

func (w *workspaceCompute) WorkspaceCommand(ctx context.Context, kind nodeapi.CommandKind,
	_ nodeapi.WorkspaceCommand, draining bool,
) nodeapi.CommandResult {
	w.ctxs = append(w.ctxs, ctx)
	w.asked = append(w.asked, kind)
	w.draining = append(w.draining, draining)

	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{Stopped: true}}
}

// A WORKSPACE COMMAND IS RUN ONLY ON THE WIRE THAT CARRIES IT, and refused by name
// below it, so a plane that sent one to a pairing that never agreed to it records
// nothing a refusal would prove.
func TestAWorkspaceCommandRunsOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "c1", Kind: nodeapi.CommandWorkspaceDestroy,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	older := &workspaceCompute{}

	res := execute(t.Context(), older, cmd, false, nodeapi.VersionWorkspaces-1)
	if res.OK || !strings.Contains(res.Error, "needs protocol") || len(older.asked) != 0 {
		t.Fatalf("on wire %d a workspace command answered %+v and reached the runtime %d times, want a "+
			"refusal naming the protocol and none", nodeapi.VersionWorkspaces-1, res, len(older.asked))
	}

	current := &workspaceCompute{}

	res = execute(t.Context(), current, cmd, true, nodeapi.VersionWorkspaces)
	if !res.OK || res.ID != "c1" || res.Workspace == nil || !res.Workspace.Stopped {
		t.Fatalf("on wire %d a workspace command answered %+v, want the runtime's answer under its id",
			nodeapi.VersionWorkspaces, res)
	}

	if len(current.asked) != 1 || current.asked[0] != nodeapi.CommandWorkspaceDestroy || !current.draining[0] {
		t.Fatalf("the runtime was asked %v (draining %v), want one destroy told the node is draining",
			current.asked, current.draining)
	}
}

// A NODE WHOSE RUNTIME RUNS NO WORKSPACES REFUSES ONE, and so does a command that
// arrived without what it asks.
func TestAWorkspaceCommandIsRefusedWhereNothingCanRunIt(t *testing.T) {
	t.Parallel()

	cmd := nodeapi.Command{ID: "c2", Kind: nodeapi.CommandWorkspaceLaunch,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("b", 32)}}

	if res := execute(t.Context(), nil, cmd, false, nodeapi.VersionWorkspaces); res.OK ||
		!strings.Contains(res.Error, "runs no workspaces") {
		t.Fatalf("a node that runs no workspaces answered %+v", res)
	}

	empty := nodeapi.Command{ID: "c3", Kind: nodeapi.CommandWorkspaceLaunch}
	if res := execute(t.Context(), &workspaceCompute{}, empty, false, nodeapi.VersionWorkspaces); res.OK ||
		!strings.Contains(res.Error, "without what it asks") {
		t.Fatalf("a workspace command with no body answered %+v", res)
	}
}

type contextName struct{}

// A WORKSPACE START OR SUSPEND THAT HAS BEGUN IS FINISHED, NOT CANCELLED, BY A STOP, as
// a launch is: each runs under the launch context, which a stop leaves alone, and
// every other workspace command under the poll's.
func TestABegunWorkspaceStartRunsUnderTheLaunchContext(t *testing.T) {
	t.Parallel()

	poll := context.WithValue(t.Context(), contextName{}, "poll")
	launch := context.WithValue(t.Context(), contextName{}, "launch")

	for kind, want := range map[nodeapi.CommandKind]string{
		nodeapi.CommandGoldenBuild:      "launch",
		nodeapi.CommandWorkspaceLaunch:  "launch",
		nodeapi.CommandWorkspaceResume:  "launch",
		nodeapi.CommandWorkspaceFork:    "launch",
		nodeapi.CommandWorkspaceSuspend: "launch",
		nodeapi.CommandWorkspaceDestroy: "poll",
		nodeapi.CommandWorkspaceFind:    "poll",
	} {
		compute := &workspaceCompute{}
		cmd := nodeapi.Command{ID: "c1", Kind: kind, Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

		executePolled(poll, launch, nil, compute, cmd, false, time.Second, nodeapi.VersionWorkspaces)

		if len(compute.ctxs) != 1 {
			t.Fatalf("%s reached the runtime %d times, want once", kind, len(compute.ctxs))
		}

		if got := compute.ctxs[0].Value(contextName{}); got != want {
			t.Fatalf("%s ran under the %v context, want the %s context", kind, got, want)
		}
	}
}

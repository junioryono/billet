package nodeclient

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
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

// A TOKEN IS TAKEN ONLY ON THE WIRE THAT CARRIES IT (#1001): a deliver, or a start
// carrying a delivery, from a pairing that negotiated below VersionRepositoryToken is
// refused by name and never reaches the runtime, while a start with nothing to deliver
// still runs there, as an older plane sends it.
func TestATokenIsTakenOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	delivery := nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryRepositoryToken, Repository: "acme/web",
		Token: nodeapi.NewCredential("ghs_delivered"), ExpiresAt: time.Now().Add(time.Hour)}
	carrying := func() *nodeapi.WorkspaceCommand {
		return &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32),
			Deliveries: nodeapi.WorkspaceDeliveries{delivery}}
	}
	deliver := nodeapi.Command{ID: "d1", Kind: nodeapi.CommandWorkspaceDeliver, Workspace: carrying()}
	start := nodeapi.Command{ID: "s1", Kind: nodeapi.CommandWorkspaceLaunch, Workspace: carrying()}
	bare := nodeapi.Command{ID: "b1", Kind: nodeapi.CommandWorkspaceLaunch,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	older := &workspaceCompute{}

	for _, cmd := range []nodeapi.Command{deliver, start} {
		res := execute(t.Context(), older, cmd, false, nodeapi.VersionRepositoryToken-1)
		if res.OK || !strings.Contains(res.Error, "needs protocol") || strings.Contains(res.Error, "ghs_") {
			t.Errorf("on wire %d a %s carrying a token answered %+v", nodeapi.VersionRepositoryToken-1, cmd.Kind, res)
		}
	}

	if len(older.asked) != 0 {
		t.Fatalf("on wire %d the runtime was asked %v", nodeapi.VersionRepositoryToken-1, older.asked)
	}

	if res := execute(t.Context(), older, bare, false, nodeapi.VersionRepositoryToken-1); !res.OK ||
		len(older.asked) != 1 {
		t.Errorf("on wire %d a start with nothing to deliver answered %+v", nodeapi.VersionRepositoryToken-1, res)
	}

	current := &workspaceCompute{}

	for _, cmd := range []nodeapi.Command{deliver, start} {
		if res := execute(t.Context(), current, cmd, false, nodeapi.VersionRepositoryToken); !res.OK {
			t.Errorf("on wire %d a %s carrying a token answered %+v", nodeapi.VersionRepositoryToken, cmd.Kind, res)
		}
	}

	if len(current.asked) != 2 {
		t.Errorf("on wire %d the runtime was asked %v, want both", nodeapi.VersionRepositoryToken, current.asked)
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
		// A REMOVAL ON A SAVED CHECKOUT is a destroy, and runs where a destroy runs.
		nodeapi.CommandWorkspaceDestroySaved: "poll",
	} {
		compute := &workspaceCompute{}
		cmd := nodeapi.Command{ID: "c1", Kind: kind, Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

		executePolled(poll, launch, nil, compute, cmd, false, time.Second, nodeapi.Version)

		if len(compute.ctxs) != 1 {
			t.Fatalf("%s reached the runtime %d times, want once", kind, len(compute.ctxs))
		}

		if got := compute.ctxs[0].Value(contextName{}); got != want {
			t.Fatalf("%s ran under the %v context, want the %s context", kind, got, want)
		}
	}
}

// A HOME AND AN AGENT'S START ARE TAKEN ONLY ON THE WIRE THAT CARRIES THEM (#513): each
// field from a pairing below VersionHomes is refused by name and never reaches the
// runtime, and at it each does; a destroy naming a home is taken at either, since the
// node lets go of what its own record names.
func TestAHomeAndAnAgentsStartAreTakenOnlyOnTheirWire(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("a", 32)
	home := &nodeapi.HomeDelivery{Backend: config.HomesCephFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7}}
	// AN EFS HOME, whose wire is VersionHomes; a cephfs home's is VersionPlaneHomes
	// (TestACephFSHomeIsTakenOnlyFromTheWireAtWhichThePlaneProvisionsIt).
	efsHome := &nodeapi.HomeDelivery{Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7}}

	for label, c := range map[string]struct {
		cmd       nodeapi.Command
		olderTook bool
	}{
		"a home": {cmd: nodeapi.Command{Kind: nodeapi.CommandWorkspaceLaunch, Workspace: &nodeapi.WorkspaceCommand{
			Compute: compute, Deliveries: nodeapi.WorkspaceDeliveries{{Kind: nodeapi.DeliveryHome, Home: efsHome}}}}},
		"a name": {cmd: nodeapi.Command{Kind: nodeapi.CommandWorkspaceLaunch,
			Workspace: &nodeapi.WorkspaceCommand{Compute: compute, Name: "feature-x"}}},
		"a conversation": {cmd: nodeapi.Command{Kind: nodeapi.CommandWorkspaceLaunch,
			Workspace: &nodeapi.WorkspaceCommand{Compute: compute,
				AgentConversation: "550e8400-e29b-41d4-a716-446655440000"}}},
		"a resume": {cmd: nodeapi.Command{Kind: nodeapi.CommandWorkspaceLaunch,
			Workspace: &nodeapi.WorkspaceCommand{Compute: compute, AgentResume: true}}},
		"a destroy's home": {cmd: nodeapi.Command{Kind: nodeapi.CommandWorkspaceDestroy,
			Workspace: &nodeapi.WorkspaceCommand{Compute: compute, Home: home}}, olderTook: true},
	} {
		c.cmd.ID = "h1"

		older := &workspaceCompute{}
		res := execute(t.Context(), older, c.cmd, false, nodeapi.VersionHomes-1)

		if took := len(older.asked) == 1; took != c.olderTook {
			t.Errorf("%s on wire %d reached the runtime: %v, want %v (%+v)", label, nodeapi.VersionHomes-1, took,
				c.olderTook, res)
		}

		if !c.olderTook && (res.OK || !strings.Contains(res.Error, fmt.Sprintf("needs protocol %d", nodeapi.VersionHomes))) {
			t.Errorf("%s on wire %d answered %+v, want refused by its protocol", label, nodeapi.VersionHomes-1, res)
		}

		current := &workspaceCompute{}
		execute(t.Context(), current, c.cmd, false, nodeapi.VersionHomes)

		if len(current.asked) != 1 {
			t.Errorf("%s on wire %d did not reach the runtime", label, nodeapi.VersionHomes)
		}
	}
}

// A CEPHFS HOME IS TAKEN ONLY FROM THE WIRE AT WHICH THE CONTROL PLANE PROVISIONS IT
// (#1157): below VersionPlaneHomes a plane sends the owner alone, for a node that provisions
// its own, so it is refused by its protocol, naming the upgrade, and never reaches the
// runtime; at it, it does. A destroy's key-less cephfs hint is taken at either.
func TestACephFSHomeIsTakenOnlyFromTheWireAtWhichThePlaneProvisionsIt(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("a", 32)
	home := &nodeapi.HomeDelivery{Backend: config.HomesCephFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7}}
	launch := nodeapi.Command{ID: "c1", Kind: nodeapi.CommandWorkspaceLaunch, Workspace: &nodeapi.WorkspaceCommand{
		Compute: compute, Deliveries: nodeapi.WorkspaceDeliveries{{Kind: nodeapi.DeliveryHome, Home: home}}}}

	older := &workspaceCompute{}
	res := execute(t.Context(), older, launch, false, nodeapi.VersionPlaneHomes-1)

	if res.Workspace == nil || !res.Workspace.NotAttempted {
		t.Errorf("a cephfs start refused by its protocol answered %+v, want it said not attempted", res.Workspace)
	}

	if len(older.asked) != 0 || res.OK || !strings.Contains(res.Error,
		fmt.Sprintf("provisions from protocol %d", nodeapi.VersionPlaneHomes)) ||
		!strings.Contains(res.Error, "upgrade the control plane") {
		t.Errorf("a cephfs home on wire %d answered %+v (reached the runtime: %t), want refused by its protocol",
			nodeapi.VersionPlaneHomes-1, res, len(older.asked) != 0)
	}

	current := &workspaceCompute{}
	execute(t.Context(), current, launch, false, nodeapi.VersionPlaneHomes)

	if len(current.asked) != 1 {
		t.Errorf("a cephfs home on wire %d did not reach the runtime", nodeapi.VersionPlaneHomes)
	}

	destroy := nodeapi.Command{ID: "d1", Kind: nodeapi.CommandWorkspaceDestroy,
		Workspace: &nodeapi.WorkspaceCommand{Compute: compute, Home: home}}

	hinted := &workspaceCompute{}
	execute(t.Context(), hinted, destroy, false, nodeapi.VersionPlaneHomes-1)

	if len(hinted.asked) != 1 {
		t.Errorf("a destroy naming a cephfs home without its key on wire %d did not reach the runtime",
			nodeapi.VersionPlaneHomes-1)
	}
}

// A REMOVAL ON A SAVED CHECKOUT IS CARRIED OUT ONLY ON THE WIRE THAT CARRIES IT (#1039):
// from a pairing below VersionWorkspaceCheckout it is refused by name and never reaches the
// runtime, and at it, it does.
func TestARemovalOnASavedCheckoutGoesOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	remove := nodeapi.Command{ID: "r1", Kind: nodeapi.CommandWorkspaceDestroySaved,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	older := &workspaceCompute{}
	if res := execute(t.Context(), older, remove, false, nodeapi.VersionWorkspaceCheckout-1); res.OK ||
		!strings.Contains(res.Error, fmt.Sprintf("needs protocol %d", nodeapi.VersionWorkspaceCheckout)) ||
		len(older.asked) != 0 {
		t.Errorf("on wire %d a removal answered %+v after asking the runtime %v",
			nodeapi.VersionWorkspaceCheckout-1, res, older.asked)
	}

	current := &workspaceCompute{}
	if res := execute(t.Context(), current, remove, false, nodeapi.VersionWorkspaceCheckout); !res.OK ||
		len(current.asked) != 1 {
		t.Errorf("on wire %d a removal answered %+v after asking the runtime %v",
			nodeapi.VersionWorkspaceCheckout, res, current.asked)
	}
}

// A BROWSER SESSION IS STARTED ONLY ON THE WIRE THAT CARRIES IT (#1022): a browser
// launch from a pairing that negotiated below VersionBrowserSessions is refused by name
// and never reaches the runtime, and one at it does.
func TestABrowserSessionIsStartedOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	launch := nodeapi.Command{ID: "b1", Kind: nodeapi.CommandBrowserLaunch,
		Workspace: &nodeapi.WorkspaceCommand{Compute: strings.Repeat("a", 32)}}

	older := &workspaceCompute{}
	if res := execute(t.Context(), older, launch, false, nodeapi.VersionBrowserSessions-1); res.OK ||
		!strings.Contains(res.Error, fmt.Sprintf("needs protocol %d", nodeapi.VersionBrowserSessions)) ||
		len(older.asked) != 0 {
		t.Errorf("on wire %d a browser launch answered %+v after asking the runtime %v",
			nodeapi.VersionBrowserSessions-1, res, older.asked)
	}

	current := &workspaceCompute{}
	if res := execute(t.Context(), current, launch, false, nodeapi.VersionBrowserSessions); !res.OK ||
		len(current.asked) != 1 {
		t.Errorf("on wire %d a browser launch answered %+v after asking the runtime %v",
			nodeapi.VersionBrowserSessions, res, current.asked)
	}
}

// A BROWSER CONTEXT IS CARRIED ONLY ON THE WIRE THAT CARRIES IT (#1023): a save, and a
// launch restoring a profile, from a pairing below VersionBrowserContexts are refused by
// name and never reach the runtime; a launch with no profile goes on as before; and each
// reaches the runtime at it.
func TestABrowserContextIsCarriedOnlyOnTheWireThatCarriesIt(t *testing.T) {
	t.Parallel()

	compute := strings.Repeat("a", 32)
	save := nodeapi.Command{ID: "s1", Kind: nodeapi.CommandBrowserSave,
		Workspace: &nodeapi.WorkspaceCommand{Compute: compute, Browser: &nodeapi.BrowserStart{}}}
	restore := nodeapi.Command{ID: "r1", Kind: nodeapi.CommandBrowserLaunch,
		Workspace: &nodeapi.WorkspaceCommand{Compute: compute, Browser: &nodeapi.BrowserStart{
			Profile: &nodeapi.BrowserProfile{Size: 1, Digest: strings.Repeat("b", 64)}}}}
	fresh := nodeapi.Command{ID: "f1", Kind: nodeapi.CommandBrowserLaunch,
		Workspace: &nodeapi.WorkspaceCommand{Compute: compute, Browser: &nodeapi.BrowserStart{}}}

	for _, cmd := range []nodeapi.Command{save, restore} {
		older := &workspaceCompute{}
		if res := execute(t.Context(), older, cmd, false, nodeapi.VersionBrowserContexts-1); res.OK ||
			!strings.Contains(res.Error, fmt.Sprintf("carries a browser context, which needs protocol %d",
				nodeapi.VersionBrowserContexts)) || len(older.asked) != 0 {
			t.Errorf("on wire %d a %s answered %+v after asking the runtime %v", nodeapi.VersionBrowserContexts-1,
				cmd.ID, res, older.asked)
		}

		current := &workspaceCompute{}
		if res := execute(t.Context(), current, cmd, false, nodeapi.VersionBrowserContexts); !res.OK ||
			len(current.asked) != 1 {
			t.Errorf("on wire %d a %s answered %+v after asking the runtime %v", nodeapi.VersionBrowserContexts,
				cmd.ID, res, current.asked)
		}
	}

	older := &workspaceCompute{}
	if res := execute(t.Context(), older, fresh, false, nodeapi.VersionBrowserContexts-1); !res.OK ||
		len(older.asked) != 1 {
		t.Errorf("on wire %d a launch with no profile answered %+v", nodeapi.VersionBrowserContexts-1, res)
	}
}

// AN AGENT'S PROMPT IS TAKEN ONLY ON THE WIRE THAT CARRIES IT (#1321): below
// VersionAgentPrompt it is refused by name and never reaches the runtime; at it, it does.
func TestAnAgentsPromptIsTakenOnlyOnItsWire(t *testing.T) {
	t.Parallel()

	for label, ws := range map[string]nodeapi.WorkspaceCommand{
		"a prompt": {Compute: strings.Repeat("a", 32), Name: "w",
			AgentConversation: "550e8400-e29b-41d4-a716-446655440000", AgentPrompt: "do it"},
		"a mode": {Compute: strings.Repeat("a", 32), Name: "w",
			AgentConversation: "550e8400-e29b-41d4-a716-446655440000", AgentPermissionMode: nodeapi.AgentBypass},
	} {
		cmd := nodeapi.Command{ID: "p1", Kind: nodeapi.CommandWorkspaceLaunch, Workspace: &ws}

		older := &workspaceCompute{}

		res := execute(t.Context(), older, cmd, false, nodeapi.VersionAgentPrompt-1)
		if len(older.asked) != 0 || res.OK ||
			!strings.Contains(res.Error, fmt.Sprintf("needs protocol %d", nodeapi.VersionAgentPrompt)) {
			t.Errorf("%s on wire %d reached the runtime or answered %+v, want refused by its protocol", label,
				nodeapi.VersionAgentPrompt-1, res)
		}

		current := &workspaceCompute{}
		execute(t.Context(), current, cmd, false, nodeapi.VersionAgentPrompt)

		if len(current.asked) != 1 {
			t.Errorf("%s on wire %d did not reach the runtime", label, nodeapi.VersionAgentPrompt)
		}
	}
}

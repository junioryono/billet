package app

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// agentsCtl is a controller over a ledger, configured with omit, whose list allows one
// registry: what every test here starts workspaces through.
func agentsCtl(t *testing.T, omit []config.ImageComponent) (*workspacectl.Controller, *alloc.Allocator,
	*scriptedWire, *state.DB,
) {
	t.Helper()

	ctl, a, wire, db, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"registry.npmjs.org"}},
			OmitAgentHosts: omit}})

	return ctl, a, wire, db
}

// capturedGolden builds a golden through ctl, the capture's answer naming captured of its
// components as a node at wire speaks them, and answers it as the ledger recorded it.
func capturedGolden(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator, wire *scriptedWire,
	captured *[]string, speaks int,
) workspace.Golden {
	t.Helper()

	ctx := t.Context()

	g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, "inc-1")
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if _, err = a.MarkComputeRunning(ctx, b.ID, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	wire.mu.Lock()
	wire.captures, wire.captured = true, captured
	wire.wires = map[string]int{ctlNode: speaks}
	wire.mu.Unlock()

	passes(t, ctl, 4)

	wire.mu.Lock()
	wire.wires = nil
	wire.mu.Unlock()

	if wire.count(nodeapi.CommandGoldenCapture) == 0 {
		t.Fatal("the controller never asked for the golden's capture")
	}

	back, err := a.Golden(ctx, g.ID)
	if err != nil {
		t.Fatal(err)
	}

	if back.State != workspace.GoldenPublished {
		t.Fatalf("the golden is %s after its capture, want published", back.State)
	}

	return back
}

// startedFrom creates a workspace from g and answers it running, and the egress its launch
// carried.
func startedFrom(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator, wire *scriptedWire,
	g workspace.Golden,
) (workspace.Workspace, []string) {
	t.Helper()

	ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: "agents", GoldenID: g.ID, By: "test",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 3)

	launch := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch)
	if launch.Network == nil {
		t.Fatal("the launch carried no network")
	}

	// THE WORKSPACE'S OWN RECORD IS UNCHANGED: the hosts are added at every start, never
	// recorded on it.
	back, err := a.Workspace(t.Context(), ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	recorded, err := workspace.ParseNetwork(back.Network)
	if err != nil || slices.Contains(recorded.Allow, "api.anthropic.com") {
		t.Errorf("the workspace's recorded network became %v (%v)", recorded.Allow, err)
	}

	return back, launch.Network.Allow
}

// A WORKSPACE WHOSE GOLDEN CARRIES A CODING AGENT IS LAUNCHED REACHING ITS VENDOR (#1230): the
// components the capture's node named are recorded with the golden, and the agent's hosts are
// added outside the configured ceiling; an agent the operator omits adds none; a capture
// from a node whose pairing does not carry components, or that named one this billet does
// not know, records none and adds nothing.
func TestAWorkspaceReachesItsGoldensCodingAgentsVendors(t *testing.T) {
	t.Parallel()

	claude := []string{"claude-code"}

	ctl, a, wire, _ := agentsCtl(t, nil)

	g := capturedGolden(t, ctl, a, wire, &claude, nodeapi.Version)
	if g.Components == nil || !slices.Equal(*g.Components, []config.ImageComponent{config.ComponentClaudeCode}) {
		t.Fatalf("the golden recorded components %v, want what its capture named", g.Components)
	}

	_, allow := startedFrom(t, ctl, a, wire, g)
	for _, h := range config.AgentHosts(config.ComponentClaudeCode) {
		if !slices.Contains(allow, h) {
			t.Errorf("a workspace whose golden carries claude-code was launched without %s: %v", h, allow)
		}
	}

	if !slices.Contains(allow, "registry.npmjs.org") || slices.Contains(allow, "api.openai.com") {
		t.Errorf("the launch's egress is %v, want the recorded list and claude-code's hosts alone", allow)
	}

	// OMITTED.
	ctl, a, wire, _ = agentsCtl(t, []config.ImageComponent{config.ComponentClaudeCode})
	if _, omitted := startedFrom(t, ctl, a, wire, capturedGolden(t, ctl, a, wire, &claude, nodeapi.Version)); slices.Contains(omitted, "api.anthropic.com") {
		t.Errorf("an omitted agent's hosts were added: %v", omitted)
	}

	// A NODE BELOW THE WIRE THAT CARRIES THEM: whatever its answer held, none recorded.
	ctl, a, wire, _ = agentsCtl(t, nil)

	older := capturedGolden(t, ctl, a, wire, &claude, nodeapi.VersionGoldenComponents-1)
	if older.Components != nil {
		t.Errorf("a capture by a node below wire %d recorded components %v", nodeapi.VersionGoldenComponents,
			*older.Components)
	}

	if _, none := startedFrom(t, ctl, a, wire, older); !slices.Equal(none, []string{"registry.npmjs.org"}) {
		t.Errorf("a golden that records no components was launched with %v", none)
	}

	// A NAME THIS BILLET DOES NOT KNOW: none recorded, never the list read past it.
	ctl, a, wire, _ = agentsCtl(t, nil)

	unknown := []string{"claude-code", "gemini"}
	if g := capturedGolden(t, ctl, a, wire, &unknown, nodeapi.Version); g.Components != nil {
		t.Errorf("a capture naming a component this billet does not know recorded %v", *g.Components)
	}
}

// A RESUME IS GIVEN ITS GOLDEN'S AGENTS' HOSTS TOO, AND WAITS, ITS GENERATION UNCLAIMED, WHILE
// WHAT ITS GOLDEN CARRIES CANNOT BE TOLD (#1230): its golden is judged before the generation is
// claimed, which spends it, so a resume that could not be started is never begun.
func TestAResumeIsGivenItsGoldensAgentsHostsAndWaitsWhileThoseCannotBeTold(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	claude := []string{"claude-code"}

	ctl, a, wire, db := agentsCtl(t, nil)
	g := capturedGolden(t, ctl, a, wire, &claude, nodeapi.Version)
	ws, _ := startedFrom(t, ctl, a, wire, g)

	if ws.State != workspace.StateRunning {
		t.Fatalf("the workspace is %s, want running", ws.State)
	}

	if err := ctl.Request(ctx, ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 3)

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateSuspended {
		t.Fatalf("the workspace is %s (%v) after a suspend, want suspended", got.State, err)
	}

	setComponents := func(raw string) {
		t.Helper()

		if err := db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE goldens SET components = '`+raw+`' WHERE id = '`+g.ID+`'`)

			return err
		}); err != nil {
			t.Fatalf("set the golden's components: %v", err)
		}
	}

	setComponents("not json")

	if err := ctl.Request(ctx, ws.ID, workspace.RequestResume, "test"); err != nil {
		t.Fatalf("request a resume: %v", err)
	}

	passes(t, ctl, 3)

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateSuspended {
		t.Fatalf("a resume whose golden's components cannot be read left the workspace %s (%v), want suspended",
			got.State, err)
	}

	gens, err := a.Generations(ctx, ws.ID)
	if err != nil || len(gens) != 1 || gens[0].State != workspace.GenerationEligible {
		t.Fatalf("the generation is %+v (%v), want one, still eligible", gens, err)
	}

	if n := wire.count(nodeapi.CommandWorkspaceResume); n != 0 {
		t.Fatalf("a resume whose golden's components cannot be read was sent %d times", n)
	}

	setComponents(`["claude-code"]`)
	passes(t, ctl, 3)

	resume := lastStart(t, wire, nodeapi.CommandWorkspaceResume)
	if resume.Network == nil || !slices.Contains(resume.Network.Allow, "api.anthropic.com") ||
		!slices.Contains(resume.Network.Allow, "registry.npmjs.org") {
		t.Errorf("the resume carried %+v, want the recorded list and claude-code's hosts", resume.Network)
	}
}

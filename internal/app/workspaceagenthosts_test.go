package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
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

// setColumn writes raw into one row's column, as a damaged ledger or an earlier billet would
// have left it.
func setColumn(t *testing.T, db *state.DB, table, column, id, raw string) {
	t.Helper()

	ctx := t.Context()
	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE `+table+` SET `+column+` = '`+raw+`' WHERE id = '`+id+`'`)

		return err
	}); err != nil {
		t.Fatalf("set %s.%s: %v", table, column, err)
	}
}

// componentsOf is what g records of its components, failing the test on a record that does
// not read.
func componentsOf(t *testing.T, g workspace.Golden) ([]config.ImageComponent, bool) {
	t.Helper()

	list, recorded, err := g.Components.Read()
	if err != nil {
		t.Fatalf("golden %s's components: %v", g.ID, err)
	}

	return list, recorded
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

	// AT THE WIRE THAT CARRIES THEM, the lowest that does.
	g := capturedGolden(t, ctl, a, wire, &claude, nodeapi.VersionGoldenComponents)
	if list, recorded := componentsOf(t, g); !recorded ||
		!slices.Equal(list, []config.ImageComponent{config.ComponentClaudeCode}) {
		t.Fatalf("the golden recorded components %v (%v), want what its capture named", list, recorded)
	}

	_, allow := startedFrom(t, ctl, a, wire, g)
	if want := []string{"registry.npmjs.org", "api.anthropic.com", "claude.ai", "claude.com",
		"platform.claude.com"}; !slices.Equal(allow, want) {
		t.Errorf("a workspace whose golden carries claude-code was launched with %v, want %v", allow, want)
	}

	// LEFT OUT ON PURPOSE: the connectors' relay, which Claude Code runs without.
	if slices.Contains(allow, "mcp-proxy.anthropic.com") {
		t.Errorf("the launch's egress %v carries mcp-proxy.anthropic.com", allow)
	}

	// OMITTED.
	ctl, a, wire, _ = agentsCtl(t, []config.ImageComponent{config.ComponentClaudeCode})
	if _, omitted := startedFrom(t, ctl, a, wire, capturedGolden(t, ctl, a, wire, &claude, nodeapi.Version)); slices.Contains(omitted, "api.anthropic.com") {
		t.Errorf("an omitted agent's hosts were added: %v", omitted)
	}

	// A NODE BELOW THE WIRE THAT CARRIES THEM: whatever its answer held, none recorded.
	ctl, a, wire, _ = agentsCtl(t, nil)

	older := capturedGolden(t, ctl, a, wire, &claude, nodeapi.VersionGoldenComponents-1)
	if list, recorded := componentsOf(t, older); recorded {
		t.Errorf("a capture by a node below wire %d recorded components %v", nodeapi.VersionGoldenComponents, list)
	}

	if _, none := startedFrom(t, ctl, a, wire, older); !slices.Equal(none, []string{"registry.npmjs.org"}) {
		t.Errorf("a golden that records no components was launched with %v", none)
	}

	// A NAME THIS BILLET DOES NOT KNOW: none recorded, never the list read past it.
	ctl, a, wire, _ = agentsCtl(t, nil)

	unknown := []string{"claude-code", "gemini"}
	if list, recorded := componentsOf(t, capturedGolden(t, ctl, a, wire, &unknown, nodeapi.Version)); recorded {
		t.Errorf("a capture naming a component this billet does not know recorded %v", list)
	}
}

// A CREATE WHOSE GOLDEN'S RECORD OF ITS COMPONENTS DOES NOT READ WAITS, never ended (#1230):
// what its golden carries cannot be told, so it is neither launched without its agent's hosts
// nor refused for good, and once the record reads it is launched with them.
func TestACreateWaitsWhileWhatItsGoldenCarriesCannotBeTold(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	claude := []string{"claude-code"}

	ctl, a, wire, db := agentsCtl(t, nil)
	g := capturedGolden(t, ctl, a, wire, &claude, nodeapi.Version)

	ws, err := ctl.Create(ctx, workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: "waits", GoldenID: g.ID, By: "test",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	setColumn(t, db, "goldens", "components", g.ID, "not json")
	passes(t, ctl, 3)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
		t.Fatalf("a create whose golden's components cannot be read was launched %d times", n)
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateCreating {
		t.Fatalf("a create whose golden's components cannot be read is %s (%v), want still creating", got.State, err)
	}

	setColumn(t, db, "goldens", "components", g.ID, `["claude-code"]`)
	passes(t, ctl, 3)

	if launch := lastStart(t, wire, nodeapi.CommandWorkspaceLaunch); launch.Network == nil ||
		!slices.Contains(launch.Network.Allow, "api.anthropic.com") {
		t.Errorf("the create, once its golden's record read, was launched with %+v", launch.Network)
	}
}

// A RESUME WHOSE LIST AN EARLIER BILLET RECORDED PAST A WORKSPACE'S BOUND WAITS, ITS GENERATION
// UNCLAIMED, WHILE ITS GOLDEN'S AGENTS' HOSTS WOULD TAKE IT PAST A NODE'S (#1230): the list
// still reads, and the same generation resumes once the operator omits the agent.
func TestAResumeTooLongForItsAgentsHostsWaitsUntilOneIsOmitted(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	claude := []string{"claude-code"}
	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"*.example.com"}}}}

	ctl, a, wire, db, _ := controllerOnLedger(t, cfg)
	g := capturedGolden(t, ctl, a, wire, &claude, nodeapi.Version)
	ws, _ := startedFrom(t, ctl, a, wire, g)

	sealable(t, a)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 3)

	// AS AN EARLIER BILLET RECORDED IT: a node's whole bound, which reads, and with
	// claude-code's four hosts is past it.
	legacy := workspace.Network{PreviewPorts: []uint16{}}
	for i := range config.MaxEgressEntries {
		legacy.Allow = append(legacy.Allow, fmt.Sprintf("h%d.example.com", i))
	}

	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}

	setColumn(t, db, "workspaces", "network", ws.ID, string(raw))

	if err := ctl.Request(ctx, ws.ID, workspace.RequestResume, "test"); err != nil {
		t.Fatalf("request a resume: %v", err)
	}

	passes(t, ctl, 3)

	gens, err := a.Generations(ctx, ws.ID)
	if err != nil || len(gens) != 1 || gens[0].State != workspace.GenerationEligible {
		t.Fatalf("the generation is %+v (%v), want one, still eligible", gens, err)
	}

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateSuspended {
		t.Fatalf("a resume its agents' hosts would take past the bound left the workspace %s (%v), want "+
			"suspended", got.State, err)
	}

	if n := wire.count(nodeapi.CommandWorkspaceResume); n != 0 {
		t.Fatalf("a resume its agents' hosts would take past the bound was sent %d times", n)
	}

	cfg.Network.OmitAgentHosts = []config.ImageComponent{config.ComponentClaudeCode}
	passes(t, ctl, 3)

	resume := lastStart(t, wire, nodeapi.CommandWorkspaceResume)
	if resume.GenerationEvidence == nil || resume.GenerationEvidence.Generation != gens[0].Evidence.Generation {
		t.Errorf("the resume carried generation %+v, want the one that waited (%s)", resume.GenerationEvidence,
			gens[0].Evidence.Generation)
	}

	if resume.Network == nil || len(resume.Network.Allow) != config.MaxEgressEntries ||
		slices.Contains(resume.Network.Allow, "api.anthropic.com") {
		t.Errorf("the resume carried a network of %d entries, want the recorded %d and no omitted agent's",
			len(resume.Network.Allow), config.MaxEgressEntries)
	}
}

// A RESUME IS GIVEN ITS GOLDEN'S AGENTS' HOSTS TOO, AND WAITS, ITS GENERATION UNCLAIMED, WHILE
// WHAT ITS GOLDEN CARRIES CANNOT BE TOLD (#1230): its golden is judged before the generation is
// claimed, which spends it, so a resume that could not be started is never begun. The golden
// itself still reads, so nothing but that judgement holds the claim.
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

	sealable(t, a)

	if err := ctl.Request(ctx, ws.ID, workspace.RequestSuspend, "test"); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 3)

	if got, err := a.Workspace(ctx, ws.ID); err != nil || got.State != workspace.StateSuspended {
		t.Fatalf("the workspace is %s (%v) after a suspend, want suspended", got.State, err)
	}

	setComponents := func(raw string) { setColumn(t, db, "goldens", "components", g.ID, raw) }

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

// A LIST AN EARLIER BILLET RECORDED PAST A WORKSPACE'S BOUND IS NEVER A NEW WORKSPACE'S (#1230):
// a fork of a workspace with one, or a create taking a golden's default with one, is refused
// before anything is charged, whatever is omitted, since an omission lifted before its start
// would end it; and a create or fork whose golden's record of its components does not read is
// refused as could-not-tell, nothing charged, rather than charged to wait.
func TestALegacyListIsNeverANewWorkspaces(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	claude := []string{"claude-code"}
	cfg := &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"*.example.com"}}}}

	ctl, a, wire, db, _ := controllerOnLedger(t, cfg)
	g := capturedGolden(t, ctl, a, wire, &claude, nodeapi.Version)
	source, _ := startedFrom(t, ctl, a, wire, g)

	before, err := a.OpenWorkspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}

	createFrom := func(name string) error {
		_, err := ctl.Create(ctx, workspacectl.CreateRequest{
			Owner: "octocat", Organisation: "acme", Repository: "acme/web", Name: name, GoldenID: g.ID, By: "test",
		})

		return err
	}

	// WHAT ITS GOLDEN CARRIES CANNOT BE TOLD: could-not-tell, never a refusal and never charged.
	setColumn(t, db, "goldens", "components", g.ID, "not json")

	for what, err := range map[string]error{
		"fork":   func() error { _, err := ctl.Fork(ctx, source.ID, "untold", "", "test"); return err }(),
		"create": createFrom("untold"),
	} {
		if err == nil || errors.Is(err, alloc.ErrWorkspaceRefused) || !strings.Contains(err.Error(), "cannot be told") {
			t.Errorf("a %s whose golden's components cannot be read = %v, want could-not-tell", what, err)
		}
	}

	setColumn(t, db, "goldens", "components", g.ID, `["claude-code"]`)

	legacy := workspace.Network{PreviewPorts: []uint16{}}
	for i := range config.MaxEgressEntries {
		legacy.Allow = append(legacy.Allow, fmt.Sprintf("h%d.example.com", i))
	}

	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}

	setColumn(t, db, "workspaces", "network", source.ID, string(raw))
	setColumn(t, db, "goldens", "network", g.ID, string(raw))

	for _, omit := range [][]config.ImageComponent{nil, {config.ComponentClaudeCode}} {
		cfg.Network.OmitAgentHosts = omit

		if _, err := ctl.Fork(ctx, source.ID, "longer", "", "test"); !errors.Is(err, alloc.ErrWorkspaceRefused) ||
			!strings.Contains(err.Error(), "whose network an earlier billet recorded") {
			t.Errorf("omitting %v, a fork of a workspace recorded past a workspace's bound = %v, want refused", omit,
				err)
		}

		if err := createFrom("longer"); !errors.Is(err, alloc.ErrWorkspaceRefused) ||
			!strings.Contains(err.Error(), "build the golden again") {
			t.Errorf("omitting %v, a create taking a default recorded past a workspace's bound = %v, want refused "+
				"saying to build the golden again", omit, err)
		}
	}

	if after, err := a.OpenWorkspaces(ctx); err != nil || len(after) != len(before) {
		t.Errorf("refused creates and forks recorded %d workspaces, from %d (%v)", len(after), len(before), err)
	}
}

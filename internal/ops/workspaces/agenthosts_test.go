package workspaces

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
)

// SHOW SAYS WHAT A WORKSPACE'S NEXT START ADDS FOR ITS GOLDEN'S CODING AGENTS (#1230): each
// agent's hosts, those its own list already reaches said apart, one omitted as omitted, a
// golden that records none as such, one carrying no agent as none, and a record that does
// not read as could-not-tell; the goldens list shows a golden's components, "-" for none
// recorded and "?" for a record that does not read.
func TestShowSaysWhatAGoldensAgentsAdd(t *testing.T) {
	t.Parallel()

	carried := workspace.RecordedComponents([]config.ImageComponent{config.ComponentClaudeCode,
		config.ComponentCodex})
	lines := agentHostLines(workspace.Golden{ID: "g1", Components: carried}, workspace.Network{},
		[]config.ImageComponent{config.ComponentCodex})

	if want := []string{
		"claude-code: api.anthropic.com, claude.ai, claude.com, platform.claude.com (added at its next start, " +
			"outside server.workspaces.network.egress)",
		"codex: omitted by server.workspaces.network.omit_agent_hosts",
	}; !slices.Equal(lines, want) {
		t.Errorf("a golden carrying claude-code and an omitted codex is shown as %q, want %q", lines, want)
	}

	// THOSE ITS LIST ALREADY REACHES ARE NEVER SAID TO BE ADDED.
	covering := workspace.Network{Allow: []string{"*.anthropic.com", "claude.ai", "claude.com",
		"platform.claude.com", "api.openai.com"}}
	if want := []string{
		"claude-code: api.anthropic.com, claude.ai, claude.com, platform.claude.com, every one already in its list",
		"codex: chatgpt.com, auth.openai.com (added at its next start, outside server.workspaces.network.egress); " +
			"api.openai.com already in its list",
	}; !slices.Equal(agentHostLines(workspace.Golden{ID: "g1", Components: carried}, covering, nil), want) {
		t.Errorf("a list reaching some of its agents' hosts is shown as %q, want %q",
			agentHostLines(workspace.Golden{ID: "g1", Components: carried}, covering, nil), want)
	}

	if lines := agentHostLines(workspace.Golden{ID: "g1"}, workspace.Network{}, nil); len(lines) != 1 ||
		lines[0] != "none: golden g1 records no components, so its starts add no coding agent's hosts; build it "+
			"again for them" {
		t.Errorf("a golden recording no components is shown as %q", lines)
	}

	none := workspace.RecordedComponents([]config.ImageComponent{config.ComponentFirefox})
	if lines := agentHostLines(workspace.Golden{ID: "g1", Components: none}, workspace.Network{}, nil); len(lines) != 1 ||
		lines[0] != "none: its golden carries no coding agent" {
		t.Errorf("a golden carrying no agent is shown as %q", lines)
	}

	unread := workspace.UnreadableComponents(errors.New("golden g1: its record does not read"))
	if lines := agentHostLines(workspace.Golden{ID: "g1", Components: unread}, workspace.Network{}, nil); len(lines) != 1 ||
		lines[0] != "could not tell: golden g1: its record does not read" {
		t.Errorf("a golden whose record does not read is shown as %q", lines)
	}

	// JUDGED AGAINST THE WORKSPACE'S OWN LIST, as its next start is: one an earlier billet
	// recorded that its agents' hosts would take past a node's bound is said to be refused.
	full := workspace.Network{}
	for i := range config.MaxEgressEntries {
		full.Allow = append(full.Allow, fmt.Sprintf("host%d.example.com", i))
	}

	if lines := agentHostLines(workspace.Golden{ID: "g1", Components: carried}, full, nil); len(lines) != 1 ||
		!strings.HasPrefix(lines[0], "refused: its next start would be refused") {
		t.Errorf("a workspace whose list its agents' hosts would take past the bound is shown as %q", lines)
	}

	if got := goldenComponents(workspace.GoldenComponents{}); got != "-" {
		t.Errorf("no components recorded is listed as %q", got)
	}

	if got := goldenComponents(carried); got != "claude-code,codex" {
		t.Errorf("components are listed as %q", got)
	}

	if got := goldenComponents(workspace.RecordedComponents(nil)); got != "none" {
		t.Errorf("an empty record is listed as %q", got)
	}

	if got := goldenComponents(unread); got != "?" {
		t.Errorf("a record that does not read is listed as %q", got)
	}
}

// SHOW READS WHAT IT SAYS AS THE START DOES (#1230): the golden from the ledger, the
// workspace's recorded list, held to the configured ceiling read now, and the operator's
// omissions from that configuration.
func TestShowReadsTheAgentsHostsAsTheStartDoes(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	cfgPath, _ := goldenHost(t)

	a, db, closeDB, err := app.OpenOperator(ctx, cfgPath)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	t.Cleanup(closeDB)

	if _, err := a.RegisterNode(ctx, alloc.NodeRegistration{
		Name: "n1", Provider: config.ProviderFirecracker, VCPU: 8, Memory: 32 * config.GiB,
		WireMin: nodeapi.MinVersion, WireMax: alloc.WorkspaceWireVersion, WireVersion: alloc.WorkspaceWireVersion,
		RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: "store-1",
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	g, _, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: "acme/web", RepositoryID: 7777, Image: "ubuntu-2404-x64@verified", VCPU: 2, Memory: 4 * config.GiB,
		RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE goldens SET components = '["claude-code","codex"]' WHERE id = '`+
			g.ID+`'`)

		return err
	}); err != nil {
		t.Fatalf("record the golden's components: %v", err)
	}

	ws := workspace.Workspace{ID: "w1", GoldenID: g.ID, Network: `{"allow":["*.anthropic.com"],"preview_ports":[]}`}
	configured := &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"*.anthropic.com"}},
		OmitAgentHosts: []config.ImageComponent{config.ComponentCodex}}

	if want := []string{
		"claude-code: claude.ai, claude.com, platform.claude.com (added at its next start, outside " +
			"server.workspaces.network.egress); api.anthropic.com already in its list",
		"codex: omitted by server.workspaces.network.omit_agent_hosts",
	}; !slices.Equal(agentHostsOf(ctx, a, ws, configured), want) {
		t.Errorf("show said %q, want %q", agentHostsOf(ctx, a, ws, configured), want)
	}

	// A CEILING THAT NO LONGER COVERS ITS LIST: its next start is refused, and said so.
	narrowed := &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"registry.npmjs.org"}}}
	if lines := agentHostsOf(ctx, a, ws, narrowed); len(lines) != 1 ||
		!strings.HasPrefix(lines[0], "refused: its next start would be refused: its recorded network is wider") {
		t.Errorf("a list the configuration no longer covers is shown as %q", lines)
	}

	// A LIST THAT DOES NOT READ, OR NONE, IS THE START'S REFUSAL, judged before its golden is
	// read, as the start judges it: whatever its golden, one that is not there among them.
	for _, raw := range []string{"", "not json"} {
		unread := ws
		unread.Network, unread.GoldenID = raw, "no-such-golden"

		if lines := agentHostsOf(ctx, a, unread, configured); len(lines) != 1 ||
			!strings.HasPrefix(lines[0], "refused: its next start would be refused: ") {
			t.Errorf("a recorded network %q is shown as %q, want the start's refusal", raw, lines)
		}
	}

	if lines := agentHostsOf(ctx, a, ws, nil); len(lines) != 1 ||
		lines[0] != "refused: its next start would be refused: server.workspaces.network names no egress list" {
		t.Errorf("a configuration with no workspaces' network is shown as %q", lines)
	}

	// A FULL WORKSPACE IS JUDGED BY THE CONFIGURATION'S LEVEL (#1320): covered by a full one,
	// its agents reached through its egress, and refused by a limited one it reaches further than.
	full := ws
	full.Network = `{"allow":[],"preview_ports":[],"level":"full"}`
	fullCeiling := &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}, Level: config.EgressFull}

	if want := []string{"claude-code: reached through its full egress", "codex: reached through its full egress"}; !slices.Equal(agentHostsOf(ctx, a, full, fullCeiling), want) {
		t.Errorf("a full workspace under a full configuration is shown as %q, want %q",
			agentHostsOf(ctx, a, full, fullCeiling), want)
	}

	if lines := agentHostsOf(ctx, a, full, configured); len(lines) != 1 ||
		!strings.Contains(lines[0], "its recorded network is wider than server.workspaces.network now") ||
		!strings.Contains(lines[0], "level full reaches further than") {
		t.Errorf("a full workspace under a limited configuration is shown as %q", lines)
	}
}

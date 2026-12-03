package workspaces

import (
	"fmt"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// SHOW SAYS WHAT A WORKSPACE'S STARTS ADD FOR ITS GOLDEN'S CODING AGENTS (#1230): each agent's
// hosts, one omitted as omitted, a golden that records none as such, and one carrying no agent
// as none; the goldens list shows a golden's components, "-" for none recorded.
func TestShowSaysWhatAGoldensAgentsAdd(t *testing.T) {
	t.Parallel()

	carried := []config.ImageComponent{config.ComponentClaudeCode, config.ComponentCodex}
	lines := agentHostLines(workspace.Golden{ID: "g1", Components: &carried}, workspace.Network{},
		[]config.ImageComponent{config.ComponentCodex})

	if len(lines) != 2 || !strings.HasPrefix(lines[0], "claude-code: api.anthropic.com") ||
		lines[1] != "codex: omitted by server.workspaces.network.omit_agent_hosts" {
		t.Errorf("a golden carrying claude-code and an omitted codex is shown as %q", lines)
	}

	if lines := agentHostLines(workspace.Golden{ID: "g1"}, workspace.Network{}, nil); len(lines) != 1 ||
		!strings.Contains(lines[0], "golden g1 records no components") {
		t.Errorf("a golden recording no components is shown as %q", lines)
	}

	none := []config.ImageComponent{config.ComponentFirefox}
	if lines := agentHostLines(workspace.Golden{ID: "g1", Components: &none}, workspace.Network{}, nil); len(lines) != 1 ||
		lines[0] != "none: its golden carries no coding agent" {
		t.Errorf("a golden carrying no agent is shown as %q", lines)
	}

	// JUDGED AGAINST THE WORKSPACE'S OWN LIST, as its next start is: one its golden's agents
	// would take past the bound is said to be refused, never shown as hosts added.
	full := workspace.Network{}
	for i := range config.MaxEgressEntries {
		full.Allow = append(full.Allow, fmt.Sprintf("host%d.example.com", i))
	}

	if lines := agentHostLines(workspace.Golden{ID: "g1", Components: &carried}, full, nil); len(lines) != 1 ||
		!strings.HasPrefix(lines[0], "refused: its next start would be refused") {
		t.Errorf("a workspace whose list its agents' hosts would take past the bound is shown as %q", lines)
	}

	if got := goldenComponents(nil); got != "-" {
		t.Errorf("no components recorded is listed as %q", got)
	}

	if got := goldenComponents(&carried); got != "claude-code,codex" {
		t.Errorf("components are listed as %q", got)
	}

	empty := []config.ImageComponent{}
	if got := goldenComponents(&empty); got != "none" {
		t.Errorf("an empty record is listed as %q", got)
	}
}

package workspace

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A GOLDEN THAT CARRIES A CODING AGENT ADDS ITS HOSTS TO ITS WORKSPACES' EGRESS (#1230), once
// each, unless the operator omits it; one that records no components adds nothing, and a
// union past the bound is refused, never truncated.
func TestAGoldensCodingAgentsAddTheirHosts(t *testing.T) {
	t.Parallel()

	base := Network{Allow: []string{"registry.npmjs.org", "api.anthropic.com"}, PreviewPorts: []uint16{3000}}
	both := []config.ImageComponent{config.ComponentClaudeCode, config.ComponentCodex, config.ComponentFirefox}

	got, allowances, err := base.Effective(&both, nil)
	if err != nil {
		t.Fatal(err)
	}

	want := slices.Clone(base.Allow)
	for _, h := range append(config.AgentHosts(config.ComponentClaudeCode), config.AgentHosts(config.ComponentCodex)...) {
		if !slices.Contains(want, h) {
			want = append(want, h)
		}
	}

	if !slices.Equal(got.Allow, want) || !slices.Equal(got.PreviewPorts, base.PreviewPorts) {
		t.Errorf("the effective network is %+v, want allow %v", got, want)
	}

	if len(allowances) != 2 || allowances[0].Component != config.ComponentClaudeCode ||
		allowances[1].Component != config.ComponentCodex || allowances[0].Omitted || allowances[1].Omitted {
		t.Errorf("the allowances are %+v, want claude-code's and codex's, neither omitted", allowances)
	}

	if !slices.Equal(base.Allow, []string{"registry.npmjs.org", "api.anthropic.com"}) {
		t.Errorf("the recorded network was changed: %v", base.Allow)
	}

	// OMITTED: none of its hosts, said so.
	got, allowances, err = base.Effective(&both, []config.ImageComponent{config.ComponentCodex})
	if err != nil {
		t.Fatal(err)
	}

	if slices.Contains(got.Allow, "chatgpt.com") || len(allowances) != 2 || !allowances[1].Omitted ||
		len(allowances[1].Hosts) != 0 {
		t.Errorf("an omitted agent's hosts were added (%v), or its omission not said (%+v)", got.Allow, allowances)
	}

	// NOT RECORDED: nothing added.
	got, allowances, err = base.Effective(nil, nil)
	if err != nil || !slices.Equal(got.Allow, base.Allow) || allowances != nil {
		t.Errorf("a golden that records no components gave %+v, %+v, %v; want the network as recorded", got,
			allowances, err)
	}

	// A HOST AN ENTRY ALREADY REACHES IS NOT LISTED AGAIN: a wildcard above it, or the same
	// name in another case.
	covering := Network{Allow: []string{"*.anthropic.com", "API.OPENAI.COM"}}

	got, allowances, err = covering.Effective(&both, nil)
	if err != nil {
		t.Fatal(err)
	}

	if slices.Contains(got.Allow, "api.anthropic.com") || slices.Contains(got.Allow, "api.openai.com") ||
		!slices.Contains(got.Allow, "claude.ai") || !slices.Contains(got.Allow, "chatgpt.com") {
		t.Errorf("a list already reaching api.anthropic.com and api.openai.com became %v", got.Allow)
	}

	if len(allowances) != 2 || !slices.Contains(allowances[0].Hosts, "api.anthropic.com") {
		t.Errorf("the allowances are %+v, want every host each agent is given", allowances)
	}

	// AT A WORKSPACE'S OWN BOUND, EVERY AGENT STILL FITS: what is kept for their hosts holds them.
	atBound := Network{}
	for i := range config.MaxWorkspaceEgressEntries {
		atBound.Allow = append(atBound.Allow, fmt.Sprintf("host%d.example.com", i))
	}

	if err := atBound.Check(); err != nil {
		t.Fatalf("a list at a workspace's bound was refused: %v", err)
	}

	if _, _, err := atBound.Effective(&both, nil); err != nil {
		t.Errorf("a list at a workspace's bound, with both agents, was refused: %v", err)
	}

	// PAST THE BOUND: refused, saying how to narrow it.
	full := Network{}
	for i := range config.MaxEgressEntries {
		full.Allow = append(full.Allow, fmt.Sprintf("host%d.example.com", i))
	}

	if _, _, err := full.Effective(&both, nil); err == nil || !strings.Contains(err.Error(), "omit_agent_hosts") {
		t.Errorf("a union past the bound answered %v, want a refusal naming omit_agent_hosts", err)
	}
}

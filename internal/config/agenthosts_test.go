package config

import (
	"slices"
	"strings"
	"testing"
)

// THE AGENTS BILLET ADDS HOSTS FOR ARE THE TWO IT INSTALLS (#1230), and every host it names
// is an entry a workspace's egress takes, a name and never a wildcard or a range.
func TestEveryAgentHostIsAnEgressEntry(t *testing.T) {
	t.Parallel()

	if got := AgentComponents(); !slices.Equal(got, []ImageComponent{ComponentClaudeCode, ComponentCodex}) {
		t.Errorf("the agents billet adds hosts for are %v, want claude-code and codex", got)
	}

	// THE LISTS AS CITED, mcp-proxy.anthropic.com left out on purpose.
	if got := AgentHosts(ComponentClaudeCode); !slices.Equal(got, []string{"api.anthropic.com", "claude.ai",
		"claude.com", "platform.claude.com"}) {
		t.Errorf("claude-code's hosts are %v", got)
	}

	if got := AgentHosts(ComponentCodex); !slices.Equal(got, []string{"api.openai.com", "chatgpt.com",
		"auth.openai.com"}) {
		t.Errorf("codex's hosts are %v", got)
	}

	for _, c := range AgentComponents() {
		hosts := AgentHosts(c)
		if len(hosts) == 0 {
			t.Errorf("%s names no hosts", c)
		}

		for i, h := range hosts {
			entry, err := ParseEgressEntry(h)
			if err != nil || entry.Wildcard || entry.Prefix.IsValid() {
				t.Errorf("%s's host %q is not a plain name an egress takes: %+v, %v", c, h, entry, err)
			}

			if slices.Contains(hosts[:i], h) {
				t.Errorf("%s names %q twice", c, h)
			}
		}
	}

	if AgentHosts(ComponentFirefox) != nil {
		t.Error("a component that is no coding agent names hosts")
	}
}

// OMIT_AGENT_HOSTS READS AS WRITTEN, AND REFUSES WHAT NAMES NO CODING AGENT OR NAMES ONE TWICE.
func TestOmitAgentHostsIsReadAndChecked(t *testing.T) {
	t.Parallel()

	good := strings.Replace(goodWorkspaces, "  preview_ports: [3000, 8080]\n",
		"  preview_ports: [3000, 8080]\n  omit_agent_hosts: [codex]\n", 1)
	if good == goodWorkspaces {
		t.Fatal("the good block has changed, so this edit tests nothing")
	}

	cfg, err := Load(writeConfig(t, workspacesYAML(good)))
	if err != nil {
		t.Fatalf("a block omitting codex's hosts was refused: %v", err)
	}

	if got := cfg.Server.Workspaces.Network.OmitAgentHosts; !slices.Equal(got, []ImageComponent{ComponentCodex}) {
		t.Errorf("omit_agent_hosts read as %v", got)
	}

	for name, c := range map[string]struct{ to, want string }{
		"no coding agent": {"[firefox]", `names "firefox", which is no coding agent`},
		"not a component": {"[gemini]", `names "gemini", which is no coding agent`},
		"twice":           {"[codex, codex]", `names "codex" twice`},
	} {
		block := strings.Replace(good, "omit_agent_hosts: [codex]", "omit_agent_hosts: "+c.to, 1)

		if _, err := Load(writeConfig(t, workspacesYAML(block))); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Load answered %v, want an error saying %q", name, err, c.want)
		}
	}
}

// WHAT IS KEPT FOR THE AGENTS' HOSTS HOLDS ALL OF THEM (#1230), so a workspace's list within
// its own bound and every agent its golden can carry never pass what a node applies.
func TestTheReserveHoldsEveryAgentsHosts(t *testing.T) {
	t.Parallel()

	total := 0
	for _, c := range AgentComponents() {
		total += len(AgentHosts(c))
	}

	if total > AgentHostsReserve {
		t.Errorf("the agents name %d hosts and %d are kept for them", total, AgentHostsReserve)
	}
}

// A KEY OF THE WORKSPACES' NETWORK NAMED TWICE IS REFUSED, never read as its last: a second
// omit_agent_hosts would otherwise undo the first.
func TestAWorkspaceNetworkKeyTwiceIsRefused(t *testing.T) {
	t.Parallel()

	block := strings.Replace(goodWorkspaces, "  preview_ports: [3000, 8080]\n",
		"  preview_ports: [3000, 8080]\n  omit_agent_hosts: [codex]\n  omit_agent_hosts: []\n", 1)
	if block == goodWorkspaces {
		t.Fatal("the good block has changed, so this edit tests nothing")
	}

	_, err := Load(writeConfig(t, workspacesYAML(block)))
	if err == nil || !strings.Contains(err.Error(), `names "omit_agent_hosts" twice`) {
		t.Errorf("a block naming omit_agent_hosts twice answered %v", err)
	}
}

package config

// AgentHosts is what a coding agent a golden carries must reach to run at all (#1230): the
// hosts billet adds to the egress of every workspace whose golden carries it, outside
// server.workspaces.network's ceiling, unless server.workspaces.network.omit_agent_hosts
// names it. nil for a component that is no coding agent. The one list; read from each
// vendor's documentation, never guessed:
//
//   - claude-code, read 2026-12-02 from https://code.claude.com/docs/en/network-config
//     (the hosts Claude Code needs through a proxy or firewall): api.anthropic.com (the
//     API), and claude.ai, claude.com and platform.claude.com (sign-in and account).
//     Remote Control reaches only the API (https://code.claude.com/docs/en/remote-control).
//   - codex, read 2026-12-02 from https://help.openai.com/en/articles/9247338 (Codex
//     connects to the API and to wss://chatgpt.com/ for a ChatGPT sign-in, and to
//     *.auth.openai.com) and https://developers.openai.com/codex/auth: api.openai.com,
//     chatgpt.com and auth.openai.com. OpenAI documents wildcards; these three names are
//     narrowed from them and are not yet measured against a running Codex (a follow-up).
//
// THEY REACH MORE THAN THEIR NAMES. The egress admits the addresses a name resolves to and
// never reads the TLS server name, which is the guest's to write (ADR-028), so a workspace
// given claude.ai, claude.com or chatgpt.com reaches whatever else those addresses serve, if
// they are shared (not measured), by naming it itself; and the API hosts serve any account,
// the guest's own as well as its owner's. omit_agent_hosts is the operator's answer.
//
// Left out on purpose: mcp-proxy.anthropic.com, which relays claude.ai's remote MCP
// connectors and which the agent starts and works without; each vendor's telemetry,
// documentation, changelog and updater hosts, which the agent runs without; and the
// browser-side sign-in pages a person opens on their own machine. An operator who wants
// any of them lists it in the egress.
//
// Every agent's hosts together fit AgentHostsReserve.
func AgentHosts(c ImageComponent) []string {
	switch c {
	case ComponentClaudeCode:
		return []string{"api.anthropic.com", "claude.ai", "claude.com", "platform.claude.com"}
	case ComponentCodex:
		return []string{"api.openai.com", "chatgpt.com", "auth.openai.com"}
	default:
		return nil
	}
}

// AgentHostsReserve is how many of the MaxEgressEntries a workspace's node applies are kept
// for the hosts AgentHosts adds (#1230): at least every agent's hosts together, so a
// workspace's own list and the hosts of every agent its golden can carry always fit, whatever
// omit_agent_hosts says when it starts, and a start never finds its list too long.
const AgentHostsReserve = 8

// MaxWorkspaceEgressEntries bounds a workspace's own egress list, and every list that
// becomes one: MaxEgressEntries less what is kept for its coding agents' hosts.
const MaxWorkspaceEgressEntries = MaxEgressEntries - AgentHostsReserve

// AgentComponents is every component AgentHosts names hosts for, sorted.
func AgentComponents() []ImageComponent {
	var out []ImageComponent

	for _, c := range ImageComponents() {
		if AgentHosts(c) != nil {
			out = append(out, c)
		}
	}

	return out
}

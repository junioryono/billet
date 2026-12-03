package config

// AgentHosts is what a coding agent a golden carries must reach to run at all (#1230): the
// hosts billet adds to the egress of every workspace whose golden carries it, outside
// server.workspaces.network's ceiling, unless server.workspaces.network.omit_agent_hosts
// names it. nil for a component that is no coding agent. The one list; read from each
// vendor's documentation, never guessed:
//
//   - claude-code, read 2026-12-02 from https://code.claude.com/docs/en/network-config
//     (the hosts Claude Code needs through a proxy or firewall): api.anthropic.com (the
//     API), claude.ai, claude.com and platform.claude.com (sign-in and account), and
//     mcp-proxy.anthropic.com (remote MCP servers it connects through). Remote Control
//     reaches only the API (https://code.claude.com/docs/en/remote-control).
//   - codex, read 2026-12-02 from https://help.openai.com/en/articles/9247338 (Codex
//     connects to the API and to wss://chatgpt.com/ for a ChatGPT sign-in, and to
//     *.auth.openai.com) and https://developers.openai.com/codex/auth: api.openai.com,
//     chatgpt.com and auth.openai.com. OpenAI documents wildcards; these three names are
//     narrowed from them and are not yet measured against a running Codex (a follow-up).
//
// Left out on purpose: each vendor's telemetry, documentation, changelog and updater
// hosts, which the agent runs without, and the browser-side sign-in pages a person opens
// on their own machine.
func AgentHosts(c ImageComponent) []string {
	switch c {
	case ComponentClaudeCode:
		return []string{"api.anthropic.com", "claude.ai", "claude.com", "platform.claude.com",
			"mcp-proxy.anthropic.com"}
	case ComponentCodex:
		return []string{"api.openai.com", "chatgpt.com", "auth.openai.com"}
	default:
		return nil
	}
}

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

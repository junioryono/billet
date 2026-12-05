package workspaces

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// A GOLDEN'S BUILD NAMES ITS DEFAULT NETWORK'S LEVEL (#1320): a level of limited named alone
// adds the package managers' hosts, either flag may be given alone, and what is no level or no
// boolean is refused.
func TestABuildNamesItsDefaultNetworksLevel(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		level, packages string
		want            levelShape
	}{
		"nothing":               {"", "", levelShape{}},
		"full":                  {"full", "", levelShape{level: config.EgressFull, set: true}},
		"limited":               {"limited", "", levelShape{level: config.EgressLimited, packages: true, set: true}},
		"limited, packages off": {"limited", "false", levelShape{level: config.EgressLimited, set: true}},
		"packages alone":        {"", "true", levelShape{packages: true, set: true}},
	} {
		got, err := egressShape(c.level, c.packages)
		if err != nil || got != c.want {
			t.Errorf("%s: read as %+v (%v), want %+v", name, got, err, c.want)
		}
	}

	if _, err := egressShape("open", ""); err == nil || !strings.Contains(err.Error(), "none, limited or full") {
		t.Errorf("a level that is none answered %v", err)
	}

	if _, err := egressShape("limited", "maybe"); err == nil || !strings.Contains(err.Error(), "true or false") {
		t.Errorf("a package-managers that is no boolean answered %v", err)
	}

	full := buildNetwork(egressFlag{}, portsFlag{}, false, levelShape{level: config.EgressFull, set: true})
	if full == nil || full.Level != config.EgressFull || len(full.Allow) != 0 {
		t.Errorf("a build naming only --egress-level full recorded %+v, want a full default network", full)
	}
}

// SHOW SAYS A NETWORK'S LEVEL (#1320): full says what it reaches and what stays refused, none
// only GitHub's and the agents', limited its list and the package managers' hosts when added,
// and a network from before levels as it always did.
func TestANetworkIsShownByItsLevel(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		n    workspace.Network
		want string
	}{
		"full": {workspace.Network{Level: config.EgressFull}, "full: every public destination; internal, link-local " +
			"and metadata ranges, the host's own networks, other guests, outside resolvers and IPv6 refused"},
		"none": {workspace.Network{Level: config.EgressNone}, "none: only GitHub's runner endpoints, and its golden's " +
			"coding agents' hosts"},
		"limited with packages": {workspace.Network{Level: config.EgressLimited, Allow: []string{"a.example.com"},
			PackageManagers: true}, "limited: a.example.com, and the package managers' hosts"},
		"from before levels": {workspace.Network{Allow: []string{"a.example.com"}}, "a.example.com"},
	} {
		if got := describeEgress(c.n); got != c.want {
			t.Errorf("%s: shown as %q, want %q", name, got, c.want)
		}
	}

	carried := workspace.RecordedComponents([]config.ImageComponent{config.ComponentClaudeCode,
		config.ComponentCodex})

	lines := agentHostLines(workspace.Golden{ID: "g1", Components: carried}, workspace.Network{Level: config.EgressFull},
		[]config.ImageComponent{config.ComponentCodex})
	if len(lines) != 2 || lines[0] != "claude-code: reached through its full egress" ||
		lines[1] != "codex: omitted by server.workspaces.network.omit_agent_hosts, and reached anyway through its "+
			"full egress" {
		t.Errorf("a full workspace's agents are shown as %q", lines)
	}
}

// SHOW SAYS WHAT THE CONFIGURATION FILE DENIES EVERY WORKSPACE (#1320), read from the file as
// show reads it, and nothing where it denies nothing.
func TestShowSaysWhatTheConfigurationDenies(t *testing.T) {
	t.Parallel()

	cfgPath, _ := goldenHost(t)

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	denied := strings.Replace(string(raw), "        allow: [registry.npmjs.org]\n",
		"        allow: [registry.npmjs.org]\n        deny: [203.0.113.7/32, 198.51.100.0/24]\n", 1)
	if denied == string(raw) {
		t.Fatal("the configuration has changed, so this edit tests nothing")
	}

	if err := os.WriteFile(cfgPath, []byte(denied), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("a configuration with a deny list: %v", err)
	}

	var out bytes.Buffer
	printDenied(&out, workspacesNetworkOf(cfg))

	if want := "  denied (by this configuration file, at every level): 203.0.113.7/32, 198.51.100.0/24\n"; out.String() != want {
		t.Errorf("show said %q, want %q", out.String(), want)
	}

	out.Reset()
	printDenied(&out, &config.WorkspaceNetwork{Egress: &config.TierEgress{}})

	if out.Len() != 0 {
		t.Errorf("a configuration denying nothing showed %q", out.String())
	}
}

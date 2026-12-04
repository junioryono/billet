package config

import (
	"errors"
	"strings"
	"testing"
)

// withNodeEgress is validConfig with an egress block on its firecracker node.
func withNodeEgress(t *testing.T, block string) string {
	t.Helper()

	anchor := "    cache_pool: billet-cache\n"
	body := strings.Replace(validConfig, firecrackerNode,
		strings.Replace(firecrackerNode, anchor, anchor+block, 1), 1)
	if !strings.Contains(body, "egress:") {
		t.Fatal("the node block in validConfig has changed, so these cases patch nothing")
	}

	return body
}

// A NODE'S PROBE IS READ, AND ABSENT IS NONE (#1437).
func TestANodesOwnAddressProbeIsRead(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, withNodeEgress(t,
		"  egress:\n    own_address:\n      probe: https://ipv4.example.net/ip?format=text\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if got := cfg.Node.OwnAddressProbe(); got != "https://ipv4.example.net/ip?format=text" {
		t.Errorf("the probe read as %q", got)
	}

	cfg, err = Load(writeConfig(t, validConfig))
	if err != nil || cfg.Node.OwnAddressProbe() != "" || cfg.Node.Egress != nil {
		t.Fatalf("a node with no block has probe %q, egress %+v, %v", cfg.Node.OwnAddressProbe(), cfg.Node.Egress, err)
	}

	if (*NodeConfig)(nil).OwnAddressProbe() != "" {
		t.Error("no node has a probe")
	}
}

// A PROBE THAT IS NOT HTTPS WITH A HOST IS REFUSED, and none of what was written is quoted: an
// operator may have put a token in its query.
func TestAnOwnAddressProbeTheNodeCannotHonourIsRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, block, want string
	}{
		{"no probe", "  egress:\n    own_address: {}\n", "own_address.probe is required"},
		{"http", "  egress:\n    own_address:\n      probe: http://ipv4.example.net/?k=SECRETVALUE\n", "must be an https URL"},
		{"no host", "  egress:\n    own_address:\n      probe: https:///ip?k=SECRETVALUE\n", "names no host"},
		{"user information", "  egress:\n    own_address:\n      probe: https://u:SECRETVALUE@ipv4.example.net/\n",
			"carries user information"},
		{"a fragment", "  egress:\n    own_address:\n      probe: \"https://ipv4.example.net/#SECRETVALUE\"\n", "carries a fragment"},
		{"not a URL", "  egress:\n    own_address:\n      probe: \"https://ipv4.example.net/%zzSECRETVALUE\"\n", "is not a URL"},
		{"a block that changes nothing", "  egress: {}\n", "node.egress changes nothing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := loadErr(t, withNodeEgress(t, tc.block))
			if !strings.Contains(got, tc.want) {
				t.Fatalf("refused with %q, want it to say %q", got, tc.want)
			}

			if strings.Contains(got, "SECRETVALUE") {
				t.Fatalf("the refusal quotes the probe: %q", got)
			}
		})
	}
}

// ONLY A FIRECRACKER NODE RUNS WORKSPACES, so only one learns an address to refuse them.
func TestAnOwnAddressIsAdmittedOnlyOnAFirecrackerNode(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		provider ProviderKind
		admitted bool
	}{
		{ProviderFirecracker, true},
		{ProviderDocker, false},
		{ProviderTart, false},
		{ProviderEC2, false},
		{ProviderCodeBuild, false},
	} {
		c := &Config{Node: &NodeConfig{Provider: tc.provider,
			Egress: &NodeEgress{OwnAddress: &NodeOwnAddress{Probe: "https://ipv4.example.net/"}}}}
		got := errors.Join(c.validateEgressNode()...)

		switch {
		case tc.admitted && got != nil:
			t.Errorf("%s: refused: %v", tc.provider, got)
		case !tc.admitted && (got == nil || !strings.Contains(got.Error(), "only a firecracker node runs workspaces")):
			t.Errorf("%s: answered %v, want a refusal naming firecracker", tc.provider, got)
		}
	}
}

// THE PLANE'S REQUIREMENT IS READ, AND ABSENT IS OFF (#1437).
func TestRequireOwnAddressIsRead(t *testing.T) {
	t.Parallel()

	with := func(egress string) string {
		block := strings.Replace(goodWorkspaces,
			"  egress:\n    allow: [registry.npmjs.org, \"*.example.com\", 203.0.113.0/24]\n", "  egress:\n"+egress, 1)
		if block == goodWorkspaces {
			t.Fatal("the good block has changed, so this edit tests nothing")
		}

		return workspacesYAML(block)
	}

	cfg, err := Load(writeConfig(t, with("    level: full\n    require_own_address: true\n")))
	if err != nil {
		t.Fatalf("require_own_address was refused: %v", err)
	}

	if !cfg.Server.Workspaces.Network.RequireOwnAddress {
		t.Error("require_own_address: true read as off")
	}

	cfg, err = Load(writeConfig(t, with("    level: full\n")))
	if err != nil || cfg.Server.Workspaces.Network.RequireOwnAddress {
		t.Fatalf("absent read as %v, %v", cfg.Server.Workspaces.Network.RequireOwnAddress, err)
	}

	// A BLANK OR NULL VALUE IS REFUSED, never read as false: a template that rendered nothing
	// would otherwise place freely.
	for _, value := range []string{"sometimes", "", "null", "~", "[true]"} {
		if got := loadErr(t, with("    level: full\n    require_own_address: "+value+"\n")); !strings.Contains(got,
			"require_own_address must be true or false") {
			t.Errorf("require_own_address: %q was refused with %q", value, got)
		}
	}

	if got := loadErr(t, with("    level: full\n    require_own_address: true\n    require_own_address: false\n")); !strings.Contains(got,
		`names "require_own_address" twice`) {
		t.Errorf("a key twice was refused with %q", got)
	}
}

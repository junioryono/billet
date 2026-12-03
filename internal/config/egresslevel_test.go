package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// A WORKSPACE'S EGRESS NAMES ITS LEVEL (#1320): read as written, a level of limited alone adds
// the package managers' hosts, a list with no level reads as it always has, and what a level
// cannot mean is refused saying what to write instead.
func TestAWorkspacesEgressLevelIsReadAndChecked(t *testing.T) {
	t.Parallel()

	with := func(egress string) string {
		block := strings.Replace(goodWorkspaces,
			"  egress:\n    allow: [registry.npmjs.org, \"*.example.com\", 203.0.113.0/24]\n", "  egress:\n"+egress, 1)
		if block == goodWorkspaces {
			t.Fatal("the good block has changed, so this edit tests nothing")
		}

		return workspacesYAML(block)
	}

	for name, c := range map[string]struct {
		egress   string
		level    EgressLevel
		packages bool
		allow    int
	}{
		"a list, no level":      {"    allow: [registry.npmjs.org]\n", "", false, 1},
		"full alone":            {"    level: full\n", EgressFull, false, 0},
		"none alone":            {"    level: none\n", EgressNone, false, 0},
		"limited alone":         {"    level: limited\n", EgressLimited, true, 0},
		"limited, packages off": {"    level: limited\n    package_managers: false\n", EgressLimited, false, 0},
		"a list with packages":  {"    allow: [a.example.com]\n    package_managers: true\n", "", true, 1},
		"limited with a list":   {"    level: limited\n    allow: [a.example.com, b.example.com]\n", EgressLimited, true, 2},
	} {
		cfg, err := Load(writeConfig(t, with(c.egress)))
		if err != nil {
			t.Errorf("%s: refused: %v", name, err)

			continue
		}

		n := cfg.Server.Workspaces.Network
		if level, packages := n.EgressShape(); level != c.level || packages != c.packages || n.Egress == nil ||
			len(n.Egress.Allow) != c.allow {
			t.Errorf("%s: read as level %q, packages %v, %d entries; want %q, %v, %d", name, level, packages,
				len(n.Egress.Allow), c.level, c.packages, c.allow)
		}
	}

	for name, c := range map[string]struct{ egress, want string }{
		"full with a list":       {"    level: full\n    allow: [a.example.com]\n", "level full takes no list: use level limited"},
		"none with a list":       {"    level: none\n    allow: [a.example.com]\n", "level none takes no list"},
		"none with packages":     {"    level: none\n    package_managers: true\n", "package_managers is level limited's"},
		"full with packages":     {"    level: full\n    package_managers: true\n", "package_managers is level limited's"},
		"no such level":          {"    level: open\n", `level is "open", and is none, limited or full`},
		"a level past bounds":    {"    level: " + strings.Repeat("x", 300) + "\n", `"` + strings.Repeat("x", 64) + `"…, and is none`},
		"a level that is a list": {"    level: [full]\n", "level must be none, limited or full"},
		"packages not a bool":    {"    level: limited\n    package_managers: yes please\n", "must be true or false"},
		"a key twice":            {"    level: none\n    level: full\n", `egress names "level" twice`},
		"no such key":            {"    level: full\n    open: true\n", `egress has no key "open"`},
	} {
		if _, err := Load(writeConfig(t, with(c.egress))); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Load answered %v, want an error saying %q", name, err, c.want)
		}
	}

	// WITH THE PACKAGE MANAGERS' HOSTS ADDED, ROOM IS KEPT FOR THEM, and the refusal says how much.
	list := func(n int) string {
		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf("h%d.example.com", i)
		}

		return "    level: limited\n    allow: [" + strings.Join(names, ", ") + "]\n"
	}

	room := MaxWorkspaceEgressEntries - PackageHostsReserve
	if _, err := Load(writeConfig(t, with(list(room)))); err != nil {
		t.Errorf("a list of %d with the package managers' hosts was refused: %v", room, err)
	}

	if _, err := Load(writeConfig(t, with(list(room+1)))); err == nil ||
		!strings.Contains(err.Error(), fmt.Sprintf("has %d entries, over the %d a workspace may have with "+
			"package_managers", room+1, room)) {
		t.Errorf("a list of %d with the package managers' hosts answered %v, want the room said", room+1, err)
	}
}

// THE LEVELS ORDER AS THEY REACH, the empty level being limited, and nothing that is no level
// is within any ceiling.
func TestTheEgressLevelsOrderAsTheyReach(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		l, ceiling EgressLevel
		within     bool
	}{
		{EgressNone, EgressLimited, true}, {EgressLimited, EgressLimited, true}, {"", EgressLimited, true},
		{EgressLimited, "", true}, {EgressFull, EgressLimited, false}, {EgressLimited, EgressNone, false},
		{EgressFull, EgressFull, true}, {EgressNone, EgressFull, true}, {"open", EgressFull, false},
		{EgressNone, "open", false},
	} {
		if got := c.l.Within(c.ceiling); got != c.within {
			t.Errorf("%q within %q = %v, want %v", c.l, c.ceiling, got, c.within)
		}
	}
}

// THE PACKAGE MANAGERS' HOSTS ARE NAMES AN EGRESS TAKES, ONCE EACH, FITTING THEIR RESERVE, and none
// is one every list reaches already.
func TestThePackageHostsAreNamesThatFitTheirReserve(t *testing.T) {
	t.Parallel()

	hosts := PackageHosts()
	if len(hosts) == 0 || len(hosts) > PackageHostsReserve {
		t.Fatalf("%d package hosts, and %d are kept for them", len(hosts), PackageHostsReserve)
	}

	for i, h := range hosts {
		entry, err := ParseEgressEntry(h)
		if err != nil || entry.Wildcard || entry.Prefix.IsValid() {
			t.Errorf("package host %q is not a plain name an egress takes: %+v, %v", h, entry, err)
		}

		if slices.Contains(hosts[:i], h) {
			t.Errorf("package host %q is named twice", h)
		}

		if slices.Contains(GitHubRunnerEndpoints(), h) {
			t.Errorf("package host %q is one every list reaches already", h)
		}
	}
}

// THE OPERATOR'S DENY LIST IS READ AND CHECKED (#1320): IPv4 networks with no host bits, once
// each and at most MaxEgressDeny, refused saying what to write instead.
func TestTheDenyListIsReadAndChecked(t *testing.T) {
	t.Parallel()

	with := func(egress string) string {
		block := strings.Replace(goodWorkspaces,
			"  egress:\n    allow: [registry.npmjs.org, \"*.example.com\", 203.0.113.0/24]\n", "  egress:\n"+egress, 1)
		if block == goodWorkspaces {
			t.Fatal("the good block has changed, so this edit tests nothing")
		}

		return workspacesYAML(block)
	}

	cfg, err := Load(writeConfig(t, with("    level: full\n    deny: [203.0.113.7/32, 198.51.100.0/24]\n")))
	if err != nil {
		t.Fatalf("a deny list was refused: %v", err)
	}

	if got := cfg.Server.Workspaces.Network.Deny; !slices.Equal(got, []string{"203.0.113.7/32", "198.51.100.0/24"}) {
		t.Errorf("the deny list read as %v", got)
	}

	many := make([]string, MaxEgressDeny+1)
	for i := range many {
		many[i] = fmt.Sprintf("198.51.%d.0/24", i)
	}

	if _, err := Load(writeConfig(t, with("    level: full\n    deny: ["+strings.Join(many[:MaxEgressDeny], ", ")+"]\n"))); err != nil {
		t.Errorf("a deny list of exactly %d was refused: %v", MaxEgressDeny, err)
	}

	for name, c := range map[string]struct{ deny, want string }{
		"not a network": {"[203.0.113.7]", `"203.0.113.7" is not an IPv4 network`},
		"IPv6":          {"[\"2001:db8::/32\"]", "is not an IPv4 network"},
		"host bits":     {"[203.0.113.7/24]", "has host bits set; write 203.0.113.0/24"},
		"twice":         {"[203.0.113.7/32, 203.0.113.7/32]", "names \"203.0.113.7/32\" twice"},
		"too many":      {"[" + strings.Join(many, ", ") + "]", fmt.Sprintf("over the %d it may have", MaxEgressDeny)},
	} {
		if _, err := Load(writeConfig(t, with("    level: full\n    deny: "+c.deny+"\n"))); err == nil ||
			!strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: Load answered %v, want an error saying %q", name, err, c.want)
		}
	}
}

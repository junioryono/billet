package config

import (
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// workspacesYAML is validConfig with a `server.workspaces` block.
func workspacesYAML(block string) string {
	indented := "  workspaces:\n"
	for _, line := range strings.Split(strings.TrimRight(block, "\n"), "\n") {
		indented += "    " + line + "\n"
	}

	return strings.Replace(validConfig, "  max_memory: 480GiB\n", "  max_memory: 480GiB\n"+indented, 1)
}

const goodWorkspaces = `idle_warning: 2h
max_per_owner: 5
golden_images: [acme-web@verified, acme-api@verified]
max_vcpu: 8
max_memory: 16GiB
network:
  egress:
    allow: [registry.npmjs.org, "*.example.com", 203.0.113.0/24]
  preview_ports: [3000, 8080]
`

// A FORK IS NOT YET MADE UNIQUE BEFORE IT RUNS, so even a good block is refused,
// naming where that is tracked, and nothing a user writes turns workspaces on; the
// refusal is the only error a good block gets.
func TestAWorkspacesBlockIsRefusedUntilAForkIsMadeUnique(t *testing.T) {
	t.Parallel()

	_, err := Load(writeConfig(t, workspacesYAML(goodWorkspaces)))
	if err == nil || !strings.Contains(err.Error(), "not yet made unique") || !strings.Contains(err.Error(), "#938") {
		t.Fatalf("a good workspaces block loaded with %v, want a refusal naming #938", err)
	}

	if strings.Count(err.Error(), "server.workspaces") != 1 {
		t.Errorf("a good block was refused for more than the barrier: %v", err)
	}
}

// A GOOD BLOCK'S NETWORK READS AS IT WAS WRITTEN.
func TestAWorkspacesNetworkDecodes(t *testing.T) {
	t.Parallel()

	var w WorkspacesConfig
	if err := yaml.Unmarshal([]byte(goodWorkspaces), &w); err != nil {
		t.Fatalf("decode: %v", err)
	}

	n := w.Network
	if n == nil || n.Egress == nil || len(n.Egress.Allow) != 3 || n.Egress.Allow[1] != "*.example.com" ||
		len(n.PreviewPorts) != 2 || n.PreviewPorts[1] != 8080 {
		t.Errorf("the network read as %+v", n)
	}
}

// A WORKSPACE'S EGRESS IS ALWAYS A LIST: a block naming no network, or an egress with
// nothing in it, is refused rather than run open; `allow: []` is a list.
func TestAWorkspacesBlockNamesItsNetwork(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		block string
		want  string
	}{
		"no network":    {strings.Split(goodWorkspaces, "network:")[0], "network.egress is required"},
		"no egress":     {strings.Split(goodWorkspaces, "network:")[0] + "network:\n  preview_ports: [3000]\n", "network.egress is required"},
		"an empty one":  {strings.Split(goodWorkspaces, "network:")[0] + "network:\n  egress:\n", "always a list"},
		"a stray key":   {strings.Split(goodWorkspaces, "network:")[0] + "network:\n  egress: {allow: []}\n  ingress: {}\n", `no key "ingress"`},
		"only GitHub's": {strings.Split(goodWorkspaces, "network:")[0] + "network:\n  egress: {allow: []}\n", ""},
	} {
		_, err := Load(writeConfig(t, workspacesYAML(tc.block)))

		switch {
		case tc.want == "" && (err == nil || strings.Count(err.Error(), "server.workspaces") != 1):
			t.Errorf("%s: Load = %v, want only the barrier's refusal", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: Load = %v, want an error saying %q", name, err, tc.want)
		}
	}
}

// AN ENTRY COVERS ANOTHER ONLY WHERE EVERY DESTINATION OF THE OTHER IS ITS OWN: a name
// itself, a wildcard the names and wildcards below it and never its own domain, a prefix
// the prefixes inside it; a name never covers a wildcard, nor a prefix a name.
func TestAnEgressEntryCoversOnlyWhatItReaches(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		entry, other string
		covers       bool
	}{
		{"example.com", "example.com", true},
		{"example.com", "api.example.com", false},
		{"example.com", "*.example.com", false},
		{"*.example.com", "api.example.com", true},
		{"*.example.com", "a.b.example.com", true},
		{"*.example.com", "example.com", false},
		{"*.example.com", "*.example.com", true},
		{"*.example.com", "*.api.example.com", true},
		{"*.api.example.com", "*.example.com", false},
		{"*.example.com", "badexample.com", false},
		{"203.0.113.0/24", "203.0.113.7", true},
		{"203.0.113.0/24", "203.0.113.128/25", true},
		{"203.0.113.128/25", "203.0.113.0/24", false},
		{"203.0.113.0/24", "198.51.100.1", false},
		{"203.0.113.0/24", "example.com", false},
		{"example.com", "203.0.113.7", false},
	} {
		entry, err := ParseEgressEntry(tc.entry)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.entry, err)
		}

		other, err := ParseEgressEntry(tc.other)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.other, err)
		}

		if got := entry.Covers(other); got != tc.covers {
			t.Errorf("%q covers %q: %t, want %t", tc.entry, tc.other, got, tc.covers)
		}
	}
}

// EVERY VALUE OF THE BLOCK REACHES WHAT READS IT, as the control plane and the
// operator's commands read it.
func TestAWorkspacesBlocksValuesReachTheirReaders(t *testing.T) {
	t.Parallel()

	w := &WorkspacesConfig{
		IdleWarning: "2h", MaxPerOwner: 5, GoldenImages: []string{"acme-web@verified", "acme-api@verified"},
		MaxVCPU: 8, MaxMemory: 16 * GiB,
	}

	if got := w.IdleWarningDuration(); got != 2*time.Hour {
		t.Errorf("idle warning %s, want 2h", got)
	}

	if !w.AllowsGoldenImage("acme-api@verified") || w.AllowsGoldenImage("acme-api") {
		t.Errorf("the golden image allowlist is not exact: %v", w.GoldenImages)
	}

	if err := w.FitsGoldenShape(8, 16*GiB); err != nil {
		t.Errorf("a golden at the bound was refused: %v", err)
	}

	if err := w.FitsGoldenShape(9, 16*GiB); err == nil {
		t.Errorf("a golden above max_vcpu was admitted")
	}

	if err := w.FitsGoldenShape(8, 17*GiB); err == nil {
		t.Errorf("a golden above max_memory was admitted")
	}
}

// ABSENT IS NONE: a control plane with no block runs no workspace, and its idle
// warning is the default.
func TestNoWorkspacesBlockRunsNone(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, validConfig))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	w := cfg.Server.Workspaces
	if w != nil {
		t.Fatalf("a config naming no workspaces has a block: %+v", w)
	}

	if w.AllowsGoldenImage("anything") {
		t.Error("a control plane with no block admits a golden image")
	}

	if err := w.FitsGoldenShape(1, GiB); err == nil {
		t.Error("a control plane with no block admits a golden")
	}

	if got := w.IdleWarningDuration(); got != DefaultWorkspaceIdleWarning {
		t.Errorf("the default idle warning is %s, want %s", got, DefaultWorkspaceIdleWarning)
	}
}

// EACH REFUSAL, by the clause that says why, beside the good block it edits.
func TestAWorkspacesBlockRefusesWhatItCannotHonour(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, from, to, want string
	}{
		{"an idle warning that does not parse", "idle_warning: 2h", "idle_warning: two hours", "not a Go duration"},
		{"an idle warning under a minute", "idle_warning: 2h", "idle_warning: 30s", "under a minute"},
		{"a negative owner bound", "max_per_owner: 5", "max_per_owner: -1", "must not be negative"},
		{"a negative vcpu bound", "max_vcpu: 8", "max_vcpu: -2", "max_vcpu must not be negative"},
		{"a padded golden image", "acme-api@verified]", "' acme-api@verified']", "surrounding whitespace"},
		{"a golden image twice", "acme-api@verified]", "acme-web@verified]", "listed twice"},
		{"an entry that does not parse", "registry.npmjs.org,", "registry npmjs,", "network.egress"},
		{"an entry twice", "203.0.113.0/24]", "registry.npmjs.org]", "lists \"registry.npmjs.org\" twice"},
		{"preview port 0", "[3000, 8080]", "[0, 8080]", "names port 0"},
		{"a preview port twice", "[3000, 8080]", "[8080, 8080]", "port 8080 twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if !strings.Contains(goodWorkspaces, tc.from) {
				t.Fatalf("the good block has changed, so this edit tests nothing: %q", tc.from)
			}

			_, err := Load(writeConfig(t, workspacesYAML(strings.Replace(goodWorkspaces, tc.from, tc.to, 1))))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load answered %v, want an error saying %q", err, tc.want)
			}
		})
	}
}

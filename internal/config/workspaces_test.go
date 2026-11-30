package config

import (
	"strings"
	"testing"
	"time"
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
`

// NO BACKEND RUNS A WORKSPACE YET, so even a good block is refused, naming where the
// backend is tracked, and nothing a user writes turns workspaces on.
func TestAWorkspacesBlockIsRefusedUntilABackendRunsThem(t *testing.T) {
	t.Parallel()

	_, err := Load(writeConfig(t, workspacesYAML(goodWorkspaces)))
	if err == nil || !strings.Contains(err.Error(), "no backend runs workspaces yet") ||
		!strings.Contains(err.Error(), "#976") {
		t.Fatalf("a good workspaces block loaded with %v, want a refusal saying no backend runs them yet", err)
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

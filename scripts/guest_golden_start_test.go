package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A WORKSPACE RESTORED FROM AN APPLICATION'S GOLDEN STARTS ITS STACK AS A UNIT OF ITS OWN
// (#518), once its checkout is mounted, only when its golden recorded the declaration it was
// built from, and --no-block, so nothing waits on it; a guest without billet, a workspace with
// no checkout, a golden with no declaration recorded or a unit that does not start leaves the
// branch to finish. Executed against a systemd-run that records what it was asked.
func TestTheWorkspaceAgentStartsItsApplicationsStack(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_STACK_START")

	if strings.Contains(block, "fetch") {
		t.Fatal("the stack's start reads the metadata, so a host could name what it starts")
	}

	for _, tc := range []struct {
		name       string
		noBillet   bool
		noCheckout bool
		noSpec     bool
		startFails bool
		started    bool
	}{
		{name: "an application's workspace", started: true},
		{name: "no billet in the guest", noBillet: true},
		{name: "no checkout mounted", noCheckout: true},
		{name: "a golden of its image alone", noSpec: true},
		{name: "a unit that does not start", startFails: true, started: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			spec := filepath.Join(dir, "golden-application.json")

			billet := filepath.Join(dir, "billet")
			if !tc.noBillet {
				if err := forkSafeWriteFile(billet, []byte("#!/bin/sh\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			if !tc.noSpec {
				if err := os.WriteFile(spec, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			mounted := filepath.Join(dir, "work", "acme", "web")
			if tc.noCheckout {
				mounted = ""
			}

			script := `set -euo pipefail
log() { echo "billet-agent: $*" >&2; }
systemd-run() {
	echo "systemd-run $*" >>"$CALLS"
	return "$START"
}
workspace_checkout=$MOUNTED
` + block + `
echo after >>"$CALLS"
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "GUEST_BILLET="+billet, "MOUNTED="+mounted,
				"BILLET_GOLDEN_SPEC="+spec, "START="+map[bool]string{false: "0", true: "1"}[tc.startFails])

			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the block failed the workspace's branch: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			want := []string{"after"}
			if tc.started {
				want = []string{"systemd-run --unit=billet-golden-start.service --collect --quiet --no-block " + billet +
					" guest golden start", "after"}
			}

			if got := strings.Split(strings.TrimSpace(string(raw)), "\n"); !slices.Equal(got, want) {
				t.Errorf("the block asked %v, want %v", got, want)
			}
		})
	}
}

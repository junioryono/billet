package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// THE CHECKOUT SERVICE (#1039) SHIPS AS A UNIT OF ITS OWN, root's, restarted whenever it
// ends and enabled nowhere, which only a workspace's agent starts; the image's gate holds it
// as the build writes it.
func TestTheCheckoutServiceShipsAsAUnitOnlyTheAgentStarts(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	_, rest, found := strings.Cut(string(raw), `"$rootfs/etc/systemd/system/billet-guest-checkout.service" <<'UNIT'`)
	if !found {
		t.Fatal("the image ships no billet-guest-checkout.service")
	}

	unit, _, _ := strings.Cut(rest, "\nUNIT\n")

	for _, want := range []string{"Restart=always",
		"ExecStart=/usr/libexec/billet/billet guest checkout serve --checkout /run/billet/checkout"} {
		if !strings.Contains(unit, "\n"+want+"\n") {
			t.Errorf("the checkout service's unit lacks %s:\n%s", want, unit)
		}
	}

	for _, refused := range []string{"User=", "PrivateTmp", "PrivateMounts", "ProtectSystem", "ProtectHome",
		"[Install]", "DynamicUser"} {
		if strings.Contains(unit, refused) {
			t.Errorf("the checkout service's unit says %s:\n%s", refused, unit)
		}
	}

	if strings.Contains(string(raw), "enable billet-guest-checkout") {
		t.Error("the image enables the checkout service, which only a workspace's agent starts")
	}

	if n := strings.Count(string(raw), "systemctl start --no-block billet-guest-checkout.service"); n != 1 {
		t.Errorf("the build starts the checkout service %d times, want once", n)
	}

	gate, err := os.ReadFile("check-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"billet-guest-checkout.service",
		"'ExecStart=/usr/libexec/billet/billet guest checkout serve --checkout /run/billet/checkout'",
		"'Restart=always'", "-path '*.wants/*'"} {
		if !strings.Contains(string(gate), want) {
			t.Errorf("check-guest-image.sh does not hold the checkout service's unit as the build writes it: no %s",
				want)
		}
	}

	// ONLY IN A WORKSPACE'S BRANCH, after its checkout is mounted and before the branch
	// ends.
	workspace := agentBlock(t, "BILLET_AGENT_WORKSPACE")
	mounted := strings.Index(workspace, "if ! mount_checkout; then")
	started := strings.Index(workspace, "systemctl start --no-block billet-guest-checkout.service")
	ended := strings.LastIndex(workspace, "exit 0")

	if mounted < 0 || started < 0 || ended < 0 || mounted >= started || started >= ended {
		t.Errorf("the checkout service is started at %d of the workspace's branch, want after its checkout (%d) "+
			"and before it ends (%d)", started, mounted, ended)
	}
}

// THE CHECKOUT SERVICE STARTS IN EVERY WORKSPACE WHOSE CHECKOUT IS MOUNTED, whatever the
// host says of its terminal, with the unit's link pointed at the checkout; a guest without
// billet, a branch with no checkout, a directory where the link goes or a service that does
// not start leaves the branch to finish. Executed against a systemctl that records what it
// was asked.
func TestTheWorkspaceAgentStartsItsCheckoutServiceOnceItsCheckoutIsMounted(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_CHECKOUT_START")

	if strings.Contains(block, "fetch") {
		t.Fatal("the checkout service's start reads the metadata, so a host could keep it from starting")
	}

	for _, tc := range []struct {
		name       string
		noBillet   bool
		noCheckout bool
		occupied   bool
		startFails bool
		started    bool
		linked     bool
	}{
		{name: "mounted", started: true, linked: true},
		{name: "no billet in the guest", noBillet: true},
		{name: "no checkout mounted", noCheckout: true},
		{name: "a directory where the link goes", occupied: true},
		{name: "a service that does not start", startFails: true, started: true, linked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			checkout := filepath.Join(dir, "work", "acme", "web")
			link := filepath.Join(dir, "run", "billet", "checkout")

			if err := os.MkdirAll(checkout, 0o755); err != nil {
				t.Fatal(err)
			}

			billet := filepath.Join(dir, "billet")
			if !tc.noBillet {
				if err := forkSafeWriteFile(billet, []byte("#!/bin/sh\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			mounted := checkout
			if tc.noCheckout {
				mounted = ""
			}

			if tc.occupied {
				if err := os.MkdirAll(link, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			script := `set -euo pipefail
log() { echo "billet-agent: $*" >&2; }
systemctl() {
	echo "systemctl $*" >>"$CALLS"
	return "$START"
}
workspace_checkout=$MOUNTED
` + block + `
echo after >>"$CALLS"
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "GUEST_BILLET="+billet, "MOUNTED="+mounted,
				"BILLET_ATTACH_LINK="+link, "START="+map[bool]string{false: "0", true: "1"}[tc.startFails])

			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the block failed the workspace's branch: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			want := []string{"after"}
			if tc.started {
				want = []string{"systemctl start --no-block billet-guest-checkout.service", "after"}
			}

			if got := strings.Split(strings.TrimSpace(string(raw)), "\n"); !slices.Equal(got, want) {
				t.Errorf("the block asked %v, want %v", got, want)
			}

			if tc.occupied {
				if entries, err := os.ReadDir(link); err != nil || len(entries) != 0 {
					t.Errorf("the directory at the link's path holds %v, %v, want it left empty", entries, err)
				}

				return
			}

			target, err := os.Readlink(link)
			switch {
			case tc.linked && (err != nil || target != checkout):
				t.Errorf("the service's link leads to %q (%v), want the checkout %q", target, err, checkout)
			case !tc.linked && !errors.Is(err, os.ErrNotExist):
				t.Errorf("a service not started left its link: %q, %v", target, err)
			}
		})
	}
}

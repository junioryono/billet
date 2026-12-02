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

	for _, want := range []string{"Restart=always", "StartLimitIntervalSec=0",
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

	// THE GATE PASSES THE UNIT AS THE BUILD WRITES IT, executed against it.
	if got := runCheckoutGate(t, "\n"+unit+"\n", nil); got != "PASS" {
		t.Errorf("the image gate answers %q for the unit the build writes, want PASS", got)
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

// runCheckoutGate executes check-guest-image.sh's checkout-service block against an image
// root holding unit (nil content for none) and, for each of links, an enabling link, and
// answers what it said: PASS or FAIL. A link named "no-lib" removes usr/lib/systemd, so the
// search for what enables the unit fails.
func runCheckoutGate(t *testing.T, unit string, links []string) string {
	t.Helper()

	raw, err := os.ReadFile("check-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	_, rest, found := strings.Cut(string(raw), "# BILLET_GUEST_CHECKOUT_GATE_BEGIN\n")
	block, _, ended := strings.Cut(rest, "# BILLET_GUEST_CHECKOUT_GATE_END")

	if !found || !ended {
		t.Fatal("check-guest-image.sh no longer marks the checkout service's gate")
	}

	mnt := t.TempDir()
	system := filepath.Join(mnt, "etc", "systemd", "system")

	for _, d := range []string{system, filepath.Join(mnt, "usr", "lib", "systemd", "system")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if unit != "" {
		if err := os.WriteFile(filepath.Join(system, "billet-guest-checkout.service"), []byte(unit), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for _, link := range links {
		if link == "no-lib" {
			if err := os.RemoveAll(filepath.Join(mnt, "usr", "lib", "systemd")); err != nil {
				t.Fatal(err)
			}

			continue
		}

		dir := filepath.Join(system, link)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink("../billet-guest-checkout.service", filepath.Join(dir, "billet-guest-checkout.service")); err != nil {
			t.Fatal(err)
		}
	}

	script := "set -uo pipefail\npass() { echo PASS; }\nfail() { echo FAIL; }\nMNT=\"$1\"\n" + block

	out, err := exec.CommandContext(t.Context(), "bash", "-c", script, "gate", mnt).Output()
	if err != nil {
		t.Fatalf("the gate's block failed to run: %v", err)
	}

	return strings.TrimSpace(string(out))
}

// THE IMAGE GATE REFUSES EVERY UNIT THAT IS NOT THE ONE THE BUILD WRITES, every enabling
// link, and a search for one that failed: executed, not read.
func TestTheImageGateRefusesACheckoutServiceItCannotVouchFor(t *testing.T) {
	t.Parallel()

	good := "[Unit]\nDescription=x\nStartLimitIntervalSec=0\n\n[Service]\nType=exec\n" +
		"ExecStart=/usr/libexec/billet/billet guest checkout serve --checkout /run/billet/checkout\n" +
		"Restart=always\nRestartSec=1\n"

	for name, tc := range map[string]struct {
		unit  string
		links []string
	}{
		"no unit":               {unit: ""},
		"another command":       {unit: strings.Replace(good, "--checkout /run/billet/checkout", "", 1)},
		"not always started":    {unit: strings.Replace(good, "Restart=always", "Restart=no", 1)},
		"a start limit":         {unit: strings.Replace(good, "StartLimitIntervalSec=0\n", "", 1)},
		"an account of its own": {unit: good + "User=runner\n"},
		"installed":             {unit: good + "\n[Install]\nWantedBy=multi-user.target\n"},
		"wanted by a target":    {unit: good, links: []string{"multi-user.target.wants"}},
		"required by a target":  {unit: good, links: []string{"workspace.target.requires"}},
		"a search that failed":  {unit: good, links: []string{"no-lib"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := runCheckoutGate(t, tc.unit, tc.links); got != "FAIL" {
				t.Errorf("the image gate answers %q, want FAIL", got)
			}
		})
	}

	if got := runCheckoutGate(t, good, nil); got != "PASS" {
		t.Errorf("the image gate answers %q for a good unit, want PASS", got)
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

package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A WORKSPACE'S SECRET FILES ARE PLACED ONCE ITS CHECKOUT IS MOUNTED, AND BEFORE ANYTHING
// OF ITS OWNER'S STARTS (#1008): the agent asks the guest's billet to place them after
// mount_checkout and before the browser engine and the terminal.
func TestTheWorkspaceAgentPlacesSecretsBeforeAnythingOfTheOwnersStarts(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	script := string(raw)
	branch := strings.Index(script, `[ "$workload" = workspace ]; then`)
	mounted := strings.Index(script[branch:], "if ! mount_checkout; then")
	placed := strings.Index(script[branch:], "\tplace_secrets\n")
	engine := strings.Index(script[branch:], "\tstart_browser_engine\n")
	terminal := strings.Index(script[branch:], "guest_attach=$(fetch guest-attach")

	if branch < 0 || mounted < 0 || placed < mounted || engine < placed || terminal < placed {
		t.Errorf("the secrets are placed at %d of the workspace's branch, want after its checkout (%d) and before "+
			"its engine (%d) and its terminal (%d)", placed, mounted, engine, terminal)
	}

	if n := strings.Count(script, "\tplace_secrets\n"); n != 1 {
		t.Errorf("the agent places secrets %d times, want once", n)
	}
}

// THE AGENT PLACES SECRETS ONLY WHERE A CHECKOUT IS MOUNTED, through the guest's billet,
// and a placement that fails is said and passed: the block is executed against a billet
// that records what it was asked.
func TestTheAgentPlacesSecretsThroughItsBillet(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_SECRETS_PLACE")

	for _, tc := range []struct {
		name     string
		checkout string
		fails    bool
		noBillet bool
		want     string
		says     string
	}{
		{name: "a mounted checkout", checkout: "/work/acme/web", want: "guest secrets place --checkout /work/acme/web",
			says: "placed the workspace's secret files"},
		{name: "a placement that fails", checkout: "/work/acme/web", fails: true,
			want: "guest secrets place --checkout /work/acme/web", says: "were not all placed"},
		{name: "no checkout mounted"},
		{name: "a guest without billet", checkout: "/work/acme/web", noBillet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			billet := filepath.Join(dir, "billet")

			status := "0"
			if tc.fails {
				status = "1"
			}

			if !tc.noBillet {
				if err := forkSafeWriteFile(billet, []byte("#!/bin/sh\necho \"$*\" >>\""+calls+"\"\nexit "+status+"\n"),
					0o755); err != nil {
					t.Fatal(err)
				}
			}

			script := "set -euo pipefail\nlog() { echo \"log $*\" >>\"$CALLS\"; }\nworkspace_checkout=" + tc.checkout +
				"\nGUEST_BILLET=" + billet + "\n" + block + "\nplace_secrets\necho after >>\"$CALLS\"\n"

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls)

			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the block failed: %v\n%s", err, out)
			}

			got, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			text := string(got)
			if !strings.HasSuffix(text, "after\n") {
				t.Errorf("the agent did not go on: %s", text)
			}

			if tc.want == "" && strings.Contains(text, "guest secrets") {
				t.Errorf("%s asked billet to place secrets: %s", tc.name, text)
			}

			if tc.want != "" && !strings.Contains(text, tc.want) {
				t.Errorf("billet was asked %q, want %q", text, tc.want)
			}

			if tc.says != "" && !strings.Contains(text, tc.says) {
				t.Errorf("the agent said %q, want %q", text, tc.says)
			}
		})
	}
}

// THE RECEIVER'S UNIT IS ROOT'S, WAITED FOR, RESTARTED, AND IN THE GUEST'S OWN MOUNTS: the
// hold starts it and waits for it to say it listens (Type=notify), it comes back
// whenever it ends, and a private mount namespace would hide its ramfs from every session.
func TestTheReceiversUnitIsWaitedForAndSharesTheGuestsMounts(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	_, rest, found := strings.Cut(string(raw), `"$rootfs/etc/systemd/system/billet-guest-secrets.service" <<'UNIT'`)
	if !found {
		t.Fatal("the image ships no billet-guest-secrets.service")
	}

	unit, _, _ := strings.Cut(rest, "\nUNIT\n")

	for _, want := range []string{"Type=notify", "NotifyAccess=main", "Restart=always",
		"ExecStart=/usr/libexec/billet/billet guest secrets serve"} {
		if !strings.Contains(unit, "\n"+want+"\n") {
			t.Errorf("the receiver's unit lacks %s:\n%s", want, unit)
		}
	}

	for _, refused := range []string{"User=", "PrivateTmp", "PrivateMounts", "ProtectSystem", "ProtectHome",
		"[Install]", "DynamicUser"} {
		if strings.Contains(unit, refused) {
			t.Errorf("the receiver's unit says %s:\n%s", refused, unit)
		}
	}

	if strings.Contains(string(raw), "enable billet-guest-secrets") {
		t.Error("the image enables the receiver, which only a fork's hold starts")
	}

	if !strings.Contains(string(raw),
		"ExecStart=/usr/libexec/billet/billet guest attach-serve --dir /run/billet/checkout --secrets /run/billet/secrets") {
		t.Error("a workspace's terminal is not given the secrets' store")
	}
	// THE GATE INSISTS ON THE RECEIVER'S UNIT AS THE BUILD WRITES IT, waited for and enabled
	// nowhere: an image without it would prove a revision whose forks are never released.
	gate, err := os.ReadFile("check-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"billet-guest-secrets.service", "'ExecStart=/usr/libexec/billet/billet guest secrets serve'",
		"'Type=notify'", "-path '*.wants/*'"} {
		if !strings.Contains(string(gate), want) {
			t.Errorf("check-guest-image.sh does not hold the receiver's unit as the build writes it: no %s", want)
		}
	}
}

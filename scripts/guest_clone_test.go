package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A NEW WORKSPACE'S REPOSITORY IS CLONED ONCE ITS CHECKOUT IS MOUNTED, AND BEFORE ANYTHING
// OF ITS OWNER'S STARTS (#1150): after mount_checkout and before its secrets' files, its
// engine and its terminal, so each finds the repository, and once.
func TestTheWorkspaceAgentClonesBeforeAnythingOfTheOwnersStarts(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	script := string(raw)
	branch := strings.Index(script, `[ "$workload" = workspace ]; then`)
	mounted := strings.Index(script[branch:], "if ! mount_checkout; then")
	cloned := strings.Index(script[branch:], "\tclone_checkout\n")
	placed := strings.Index(script[branch:], "\tplace_secrets\n")
	engine := strings.Index(script[branch:], "\tstart_browser_engine\n")
	terminal := strings.Index(script[branch:], "guest_attach=$(fetch guest-attach")

	if branch < 0 || mounted < 0 || cloned < mounted || placed < cloned || engine < cloned || terminal < cloned {
		t.Errorf("the clone is at %d of the workspace's branch, want after its checkout (%d) and before its "+
			"secrets (%d), its engine (%d) and its terminal (%d)", cloned, mounted, placed, engine, terminal)
	}

	if n := strings.Count(script, "\tclone_checkout\n"); n != 1 {
		t.Errorf("the agent clones %d times, want once", n)
	}
}

// THE AGENT CLONES ONLY WHAT ITS HOST ASKED, THROUGH ITS BILLET, THE REQUEST ON STDIN AND
// NEVER A COMMAND LINE, ITS STATUS SERVICE STARTED FIRST; and whatever became of the clone
// it goes on. The block is executed against a metadata service, a systemctl and a billet
// that record what they were asked.
func TestTheAgentClonesWhatItsHostAskedThroughItsBillet(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_CLONE")
	request := `{"repository":"acme/web","ref":"feature/x"}`

	for _, tc := range []struct {
		name       string
		checkout   string
		answers    []string
		fails      bool
		noBillet   bool
		wantClone  bool
		says       string
		wantRemint bool
	}{
		{name: "asked", checkout: "/work/acme/web", answers: []string{"0 " + request}, wantClone: true},
		{name: "asked after a read that got no answer", checkout: "/work/acme/web",
			answers: []string{"1", "0 " + request}, wantClone: true, wantRemint: true, says: "asking again"},
		{name: "a clone whose outcome is not recorded", checkout: "/work/acme/web", answers: []string{"0 " + request},
			fails: true, wantClone: true, says: "could not be recorded"},
		{name: "not asked", checkout: "/work/acme/web", answers: []string{"3"}},
		{name: "a request its host withdrew", checkout: "/work/acme/web", answers: []string{"0 "}},
		{name: "no checkout mounted", answers: []string{"0 " + request}},
		{name: "a guest without billet", checkout: "/work/acme/web", answers: []string{"0 " + request},
			noBillet: true},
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
				if err := forkSafeWriteFile(billet, []byte("#!/bin/sh\necho \"billet $*\" >>\""+calls+
					"\"\necho \"stdin $(cat)\" >>\""+calls+"\"\nexit "+status+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			answers := filepath.Join(dir, "answers")
			if err := os.WriteFile(answers, []byte(strings.Join(tc.answers, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			// fetch answers each read with the next line: its status, and the value after it.
			script := "set -euo pipefail\n" +
				"log() { echo \"log $*\" >>\"$CALLS\"; }\n" +
				"remint() { echo remint >>\"$CALLS\"; }\n" +
				"sleep() { :; }\n" +
				"systemctl() { echo \"systemctl $*\" >>\"$CALLS\"; }\n" +
				"fetch() { echo \"fetch $1\" >>\"$CALLS\"; local line; line=$(head -n1 \"$ANSWERS\"); " +
				"sed -i.bak 1d \"$ANSWERS\"; local code=${line%% *}; " +
				"if [ \"$code\" = 0 ]; then printf '%s' \"${line#* }\"; fi; return \"$code\"; }\n" +
				"workspace_checkout=" + tc.checkout + "\nGUEST_BILLET=" + billet + "\n" + block +
				"\nclone_checkout\necho after >>\"$CALLS\"\n"

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "ANSWERS="+answers)

			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the block failed: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}

			text := string(raw)
			if !strings.HasSuffix(text, "after\n") {
				t.Errorf("the agent did not go on: %s", text)
			}

			started := strings.Index(text, "systemctl start --no-block billet-guest-clone.service")
			ran := strings.Index(text, "billet guest clone run --checkout /work/acme/web\n")

			if !tc.wantClone {
				if started >= 0 || ran >= 0 {
					t.Errorf("%s started the service or cloned: %s", tc.name, text)
				}

				return
			}

			if again := strings.LastIndex(text, "systemctl start --no-block billet-guest-clone.service"); again < ran {
				t.Errorf("the service was not started again once the clone ended: %s", text)
			}

			if started < 0 || ran < started {
				t.Errorf("the service was started at %d and the clone run at %d, want the service first: %s",
					started, ran, text)
			}

			// THE REQUEST ON STDIN, AND NOWHERE ON THE COMMAND LINE.
			if !strings.Contains(text, "stdin "+request+"\n") || strings.Contains(text, "billet guest clone run "+
				"--checkout /work/acme/web "+request) || strings.Count(text, "feature/x") != 1 {
				t.Errorf("billet was not handed the request on stdin alone: %s", text)
			}

			if tc.wantRemint != strings.Contains(text, "remint") {
				t.Errorf("reminted: %t, want %t: %s", strings.Contains(text, "remint"), tc.wantRemint, text)
			}

			if tc.says != "" && !strings.Contains(text, tc.says) {
				t.Errorf("the agent said %q, want %q", text, tc.says)
			}
		})
	}
}

// THE CLONE'S STATUS SERVICE IS ROOT'S, RESTARTED WHENEVER IT ENDS, AND WANTED BY NOTHING:
// only a workspace's agent starts it.
func TestTheClonesStatusUnitIsRootsAndStartedOnlyByTheAgent(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	script := string(raw)

	start := strings.Index(script, `"$rootfs/etc/systemd/system/billet-guest-clone.service" <<'UNIT'`)
	if start < 0 {
		t.Fatal("the image installs no billet-guest-clone.service")
	}

	unit, _, found := strings.Cut(script[start:], "\nUNIT\n")
	if !found {
		t.Fatal("the clone's unit has no end")
	}

	for _, want := range []string{"ExecStart=/usr/libexec/billet/billet guest clone serve", "Restart=always"} {
		if !strings.Contains(unit, want) {
			t.Errorf("the unit lacks %q:\n%s", want, unit)
		}
	}

	for _, refused := range []string{"[Install]", "User=", "PrivateMounts"} {
		if strings.Contains(unit, refused) {
			t.Errorf("the unit has %q:\n%s", refused, unit)
		}
	}
}

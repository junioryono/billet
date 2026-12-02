package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A FORK'S COPY IS MADE ONCE ITS CHECKOUT IS MOUNTED, AND BEFORE ANYTHING OF ITS OWNER'S
// STARTS (#1150): after mount_checkout and the clone, and before its secrets' files, its
// engine and its terminal, and once.
func TestTheWorkspaceAgentCopiesAForkBeforeAnythingOfTheOwnersStarts(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("build-guest-image.sh")
	if err != nil {
		t.Fatal(err)
	}

	script := string(raw)
	branch := strings.Index(script, `[ "$workload" = workspace ]; then`)
	mounted := strings.Index(script[branch:], "if ! mount_checkout; then")
	forked := strings.Index(script[branch:], "\tfork_checkout\n")
	placed := strings.Index(script[branch:], "\tplace_secrets\n")
	terminal := strings.Index(script[branch:], "guest_attach=$(fetch guest-attach")

	if branch < 0 || mounted < 0 || forked < mounted || placed < forked || terminal < forked {
		t.Errorf("the fork's copy is at %d of the workspace's branch, want after its checkout (%d) and before its "+
			"secrets (%d) and its terminal (%d)", forked, mounted, placed, terminal)
	}

	if n := strings.Count(script, "\tfork_checkout\n"); n != 1 {
		t.Errorf("the agent copies a fork %d times, want once", n)
	}
}

// THE AGENT COPIES ONLY WHAT ITS HOST ASKED, FROM A VIEW MOUNTED READ-ONLY, ITS JOURNAL NOT
// REPLAYED AND NOTHING OF IT HONOURED, THE REQUEST ON STDIN, ITS STATUS SERVICE STARTED
// FIRST, AND THE VIEW LET GO OF ONCE THE COPY ENDS; a view that will not mount leaves the
// copy no directory, so it says it could not read one. The block is executed against a
// metadata service, a systemctl, a mount and a billet that record what they were asked.
func TestTheAgentCopiesWhatItsHostAskedFromAViewMountedReadOnly(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_FORK")
	request := `{"branch":"billet/fork"}`

	for _, tc := range []struct {
		name       string
		checkout   string
		answers    []string
		mountFails bool
		// mountedBefore is a view an earlier run left mounted, and stuck one that will not
		// let go.
		mountedBefore bool
		stuck         bool
		// unreadable is a mountpoint that answers neither yes nor no, leftover an earlier run's
		// directory that is no mount point, and killed a mount whose command failed after the
		// kernel attached the device.
		unreadable bool
		leftover   bool
		killed     bool
		// stale is an unmount that answers success and leaves the view mounted, and ended an
		// outcome an earlier run in this boot recorded.
		stale bool
		ended string
		// outcomeUnread is an earlier outcome billet cannot read, and rootBlocked a view's
		// root that cannot be made.
		outcomeUnread bool
		rootBlocked   bool
		wantCopy      bool
		says          string
	}{
		{name: "asked", checkout: "/work/acme/web", answers: []string{"0 " + request}, wantCopy: true},
		{name: "asked after a read that got no answer", checkout: "/work/acme/web",
			answers: []string{"1", "0 " + request}, wantCopy: true, says: "asking again"},
		{name: "a view an earlier run left mounted", checkout: "/work/acme/web", answers: []string{"0 " + request},
			mountedBefore: true, wantCopy: true},
		{name: "a view an earlier run left mounted that will not let go", checkout: "/work/acme/web",
			answers: []string{"0 " + request}, mountedBefore: true, stuck: true, says: "could not be unmounted, or told apart"},
		{name: "an earlier run's directory that is no mount point", checkout: "/work/acme/web",
			answers: []string{"0 " + request}, leftover: true, wantCopy: true},
		{name: "a view whose mount cannot be told apart", checkout: "/work/acme/web",
			answers: []string{"0 " + request}, unreadable: true, says: "could not be unmounted, or told apart"},
		{name: "a mount killed after the kernel attached the view", checkout: "/work/acme/web",
			answers: []string{"0 " + request}, mountFails: true, killed: true, wantCopy: true},
		{name: "a mount killed after attaching that stays mounted", checkout: "/work/acme/web",
			answers: []string{"0 " + request}, mountFails: true, killed: true, stale: true,
			says: "could not be proved let go of"},
		{name: "a copy that already ended in this boot", checkout: "/work/acme/web", answers: []string{"0 " + request},
			ended: "cloned", says: "already ended"},
		{name: "a copy refused earlier in this boot", checkout: "/work/acme/web", answers: []string{"0 " + request},
			ended: "refused", says: "already ended"},
		{name: "a view with nowhere to be mounted", checkout: "/work/acme/web", answers: []string{"0 " + request},
			rootBlocked: true, says: "nowhere to be mounted"},
		{name: "a copy still pending in this boot", checkout: "/work/acme/web", answers: []string{"0 " + request},
			ended: "pending", wantCopy: true},
		{name: "an earlier copy's outcome that cannot be read", checkout: "/work/acme/web",
			answers: []string{"0 " + request}, outcomeUnread: true, says: "cannot be read"},
		{name: "an earlier run's mount that unmounts and stays mounted", checkout: "/work/acme/web",
			answers: []string{"0 " + request}, mountedBefore: true, stale: true, says: "could not be unmounted, or told apart"},
		{name: "a view that will not mount", checkout: "/work/acme/web", answers: []string{"0 " + request},
			mountFails: true, wantCopy: true, says: "did not mount"},
		{name: "not asked", checkout: "/work/acme/web", answers: []string{"3"}},
		{name: "a request its host withdrew", checkout: "/work/acme/web", answers: []string{"0 "}},
		{name: "no checkout mounted", answers: []string{"0 " + request}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			billet := filepath.Join(dir, "billet")
			viewRoot := filepath.Join(dir, "fork-view")

			if err := forkSafeWriteFile(billet, []byte("#!/bin/sh\nif [ \"$3\" = outcome ]; then [ \"$#\" = 3 ] && [ \"$1 $2\" = \"guest clone\" ] || exit 2; "+
				"if [ -n \"$OUTCOME_STATE\" ]; then echo \"$OUTCOME_STATE\"; exit 0; fi; exit 1; fi\n"+
				"echo \"billet $*\" >>\""+calls+"\"\necho \"stdin $(cat)\" >>\""+calls+"\"\n[ -d \""+viewRoot+
				"/view\" ] && echo \"view there\" >>\""+calls+"\"\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}

			answers := filepath.Join(dir, "answers")
			if err := os.WriteFile(answers, []byte(strings.Join(tc.answers, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			mountStatus := "0"
			if tc.mountFails {
				mountStatus = "1"
			}

			script := "set -euo pipefail\n" +
				"log() { echo \"log $*\" >>\"$CALLS\"; }\n" +
				"remint() { echo remint >>\"$CALLS\"; }\n" +
				"sleep() { :; }\n" +
				"systemctl() { echo \"systemctl $*\" >>\"$CALLS\"; }\n" +
				// A MOUNT KILLED AFTER THE KERNEL ATTACHED THE DEVICE leaves it mounted and fails.
				"mount() { echo \"mount $*\" >>\"$CALLS\"; if [ " + mountStatus + " = 0 ] || " +
				"[ \"${KILLED:-}\" = 1 ]; then : >\"$MOUNTED\"; fi; return " + mountStatus + "; }\n" +
				"umount() { echo \"umount $*\" >>\"$CALLS\"; if [ \"${STUCK:-}\" = 1 ]; then return 1; fi; " +
				"if [ \"${STALE:-}\" != 1 ]; then rm -f \"$MOUNTED\"; fi; }\n" +
				// AS util-linux 2.39.3 ANSWERS: 1 for a path it cannot read, 0 for a mount point, 32
				// for a directory that is none.
				"mountpoint() { if [ \"${UNREADABLE:-}\" = 1 ] || [ ! -e \"$2\" ]; then return 1; fi; " +
				"if [ -e \"$MOUNTED\" ]; then return 0; fi; return 32; }\n" +
				"fetch() { echo \"fetch $1\" >>\"$CALLS\"; local line; line=$(head -n1 \"$ANSWERS\"); " +
				"sed -i.bak 1d \"$ANSWERS\"; local code=${line%% *}; " +
				"if [ \"$code\" = 0 ]; then printf '%s' \"${line#* }\"; fi; return \"$code\"; }\n" +
				"workspace_checkout=" + tc.checkout + "\nGUEST_BILLET=" + billet + "\nGUEST_FORK_VIEW=" + viewRoot +
				"\nGUEST_FORK_DEVICE=/dev/null\n" + block + "\nfork_checkout\necho after >>\"$CALLS\"\n"

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			mounted := filepath.Join(dir, "mounted")
			if tc.mountedBefore {
				if err := os.WriteFile(mounted, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			// AN EARLIER RUN'S DIRECTORY, mounted or not, or one whose state cannot be read.
			if tc.mountedBefore || tc.unreadable || tc.leftover {
				if err := os.MkdirAll(filepath.Join(viewRoot, "view"), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			// A FILE WHERE THE VIEW'S ROOT GOES, so it cannot be made.
			if tc.rootBlocked {
				if err := os.WriteFile(viewRoot, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			stuck := "0"
			if tc.stuck {
				stuck = "1"
			}

			unreadable := "0"
			if tc.unreadable {
				unreadable = "1"
			}

			killed := "0"
			if tc.killed {
				killed = "1"
			}

			stale := "0"
			if tc.stale {
				stale = "1"
			}

			// THE OUTCOME AS billet guest clone outcome SAYS IT: pending unless a case says
			// otherwise, and nothing at all, an error, for one that cannot be read.
			outcomeState := "pending"
			if tc.ended != "" {
				outcomeState = tc.ended
			}

			if tc.outcomeUnread {
				outcomeState = ""
			}

			cmd.Env = append(os.Environ(), "CALLS="+calls, "ANSWERS="+answers, "MOUNTED="+mounted, "STUCK="+stuck,
				"UNREADABLE="+unreadable, "KILLED="+killed, "STALE="+stale, "OUTCOME_STATE="+outcomeState)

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
			mountedAt := strings.Index(text, "mount -t ext4 -o ro,noload,nosuid,nodev,noexec /dev/null "+viewRoot+"/view\n")
			view := viewRoot + "/view"
			if tc.mountFails {
				view = "/nonexistent/billet-fork-view"
			}

			ran := strings.Index(text, "billet guest clone fork --view "+view+" --checkout /work/acme/web\n")
			unmounted := strings.LastIndex(text, "umount "+viewRoot+"/view\n")

			if !tc.wantCopy {
				// ONLY A MOUNT KILLED AFTER IT ATTACHED is tried before the run stops.
				if (mountedAt >= 0 && !tc.killed) || (mountedAt < 0 && tc.killed) || ran >= 0 ||
					(!tc.stuck && !tc.unreadable && !tc.stale && tc.ended == "" && !tc.outcomeUnread && !tc.rootBlocked &&
						started >= 0) {
					t.Errorf("%s started the service, mounted or copied: %s", tc.name, text)
				}

				if tc.says != "" && !strings.Contains(text, tc.says) {
					t.Errorf("the agent said %q, want %q", text, tc.says)
				}

				return
			}

			if started < 0 || mountedAt < started || ran < mountedAt || (tc.mountFails && ran < 0) {
				t.Errorf("the service started at %d, the view mounted at %d and the copy run at %d, want them in "+
					"that order: %s", started, mountedAt, ran, text)
			}

			if again := strings.LastIndex(text, "systemctl start --no-block billet-guest-clone.service"); again < ran {
				t.Errorf("the service was not started again once the copy ended: %s", text)
			}

			if !strings.Contains(text, "stdin "+request+"\n") || strings.Count(text, "billet/fork") != 1 {
				t.Errorf("billet was not handed the request on stdin alone: %s", text)
			}

			// A MOUNT KILLED AFTER IT ATTACHED THE DEVICE is let go of before the copy says anything.
			if tc.killed {
				if first := strings.Index(text, "umount "+viewRoot+"/view\n"); first < 0 || first > ran {
					t.Errorf("a mount that failed after attaching the view was unmounted at %d, the copy run at %d: %s",
						first, ran, text)
				}

				if _, err := os.Stat(mounted); err == nil {
					t.Errorf("the view is still mounted after the run: %s", text)
				}
			}

			// A VIEW THAT MOUNTED IS LET GO OF ONCE THE COPY ENDS; ONE THAT DID NOT IS NEVER
			// HANDED TO IT: the copy is given a path that names nothing.
			if tc.mountFails && !tc.killed {
				if unmounted >= 0 {
					t.Errorf("a view that did not mount was unmounted: %s", text)
				}
			} else if !tc.mountFails && (unmounted < ran || !strings.Contains(text, "view there")) {
				t.Errorf("the view was unmounted at %d, the copy run at %d: %s", unmounted, ran, text)
			}

			if st, err := os.Stat(viewRoot); err != nil || st.Mode().Perm() != 0o700 {
				t.Errorf("the view's root is %v, %v, want root's alone", st, err)
			}

			// AN EARLIER RUN'S MOUNT IS LET GO OF BEFORE THIS RUN MOUNTS THE VIEW.
			if tc.mountedBefore {
				if first := strings.Index(text, "umount "+viewRoot+"/view\n"); first < 0 || first > mountedAt {
					t.Errorf("an earlier run's mount was unmounted at %d, the view mounted at %d: %s", first, mountedAt,
						text)
				}
			}

			if tc.says != "" && !strings.Contains(text, tc.says) {
				t.Errorf("the agent said %q, want %q", text, tc.says)
			}
		})
	}
}

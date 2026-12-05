package scripts_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// THE HOME'S PERSISTED DIRECTORIES ARE LINKED AS THE ACCOUNT, ONLY WHEN THE HOST NAMES THEM,
// WITHIN A BOUND THE START NEVER WAITS PAST (#1339): no key asks nothing of billet, a read that
// got no answer is asked again after a fresh token, and billet runs under timeout through
// setpriv as runner with an environment built from nothing, in the background into a file,
// the list as the host wrote it. A refusal, a run timeout ended, and a run that never ends at
// all (stuck where no kill reaches it) are each said, every line billet wrote first, and the
// workspace's branch goes on; the start signals nothing itself. Nothing here touches the
// home: billet holds it to its mount.
func TestTheWorkspaceLinksItsHomesPersistedDirectoriesAsItsAccount(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_PERSIST")

	const list = `[".aws/sso"]`

	run := "timeout -k 5 1 setpriv --reuid=runner --regid=runner --init-groups --inh-caps=-all -- env -i " +
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin BILLET guest home persist --entries " + list

	const unknown = "did not end within the bound"

	for _, tc := range []struct {
		name string
		// persist is what the metadata says, "" for no such key and "?-" a read that got no
		// answer first; status is what timeout ends with, "stuck" for a run that never ends.
		persist, status string
		calls           []string
		said, unsaid    []string
	}{
		{name: "no list", calls: []string{"fetch home-persist"}},
		{name: "a list", persist: list, status: "0", calls: []string{"fetch home-persist", run},
			said: []string{"persisted .aws/sso"}, unsaid: []string{unknown, "not all linked"}},
		{name: "a read that got no answer, then the list", persist: "?-" + list, status: "0",
			calls: []string{"fetch home-persist", "remint", "fetch home-persist", run},
			said:  []string{"persisted .aws/sso"}, unsaid: []string{unknown, "not all linked"}},
		{name: "a billet that refuses", persist: list, status: "1", calls: []string{"fetch home-persist", run},
			said: []string{"the home is not mounted", "were not all linked"}, unsaid: []string{unknown}},
		{name: "a billet timeout ended", persist: list, status: "124", calls: []string{"fetch home-persist", run},
			said: []string{"persisted .aws/sso", unknown}, unsaid: []string{"not all linked"}},
		{name: "a billet that never ends", persist: list, status: "stuck",
			calls: []string{"fetch home-persist", run}, said: []string{"persisted .aws/sso", unknown}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			billet := filepath.Join(dir, "billet")
			stuck := filepath.Join(dir, "stuck.pid")

			// AN EXECUTABLE AT GUEST_BILLET, which the block only tests for: timeout's stand-in
			// below is what records the call.
			if err := os.WriteFile(billet, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.Chmod(billet, 0o700); err != nil {
				t.Fatal(err)
			}

			// A STUCK RUN IS ENDED BY THE TEST, never by the block, which signals nothing.
			t.Cleanup(func() {
				if raw, err := os.ReadFile(stuck); err == nil {
					if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 1 {
						if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
							t.Errorf("end the stuck run %d: %v", pid, err)
						}
					}
				}
			})

			script := `set -euo pipefail
log() { echo "billet-agent: $*" >>"$SAID"; }
remint() {
	echo remint >>"$CALLS"
	: >"$REMINTED"
}
sleep() { command sleep 0.02; }
fetch() {
	echo "fetch $1" >>"$CALLS"
	[ "$1" = home-persist ] || return 3
	local value=$PERSIST
	case "$value" in
	'?-'*)
		[ -e "$REMINTED" ] || return 1
		value=${value#'?-'}
		;;
	esac
	[ -n "$value" ] || return 3
	printf '%s' "$value"
}
timeout() {
	echo "timeout ${*//$GUEST_BILLET/BILLET}" >>"$CALLS"
	case "$STATUS" in
	0) echo "persisted .aws/sso" ;;
	1) echo "billet guest home persist: the home is not mounted" >&2 ;;
	124) printf 'persisted .aws/sso\nnot persisted .kube: fail' ;;
	stuck)
		echo "persisted .aws/sso"
		echo "$BASHPID" >"$STUCK"
		while :; do command sleep 0.05; done
		;;
	esac
	[ "$STATUS" = stuck ] || return "$STATUS"
}
` + block + `
persist_home
echo after >>"$CALLS"
`

			// AN INDEPENDENT DEADLINE: a start that waits on the run is a failure here, never a
			// test that hangs.
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			said := filepath.Join(dir, "said")
			out := filepath.Join(dir, "run", "persist.out")
			cmd := exec.CommandContext(ctx, "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "SAID="+said, "PERSIST="+tc.persist, "STATUS="+tc.status,
				"GUEST_BILLET="+billet, "REMINTED="+filepath.Join(dir, "reminted"), "BILLET_PERSIST_OUT="+out,
				"BILLET_PERSIST_BOUND=1", "STUCK="+stuck)

			if raw, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the block failed the workspace's branch, or waited past its bound: %v\n%s", err, raw)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			got := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if want := append(slices.Clone(tc.calls), "after"); !slices.Equal(got, want) {
				t.Errorf("the block did %q, want %q", got, want)
			}

			if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the outcome's file is left: %v", err)
			}

			// NOTHING SAID IS NO FILE AT ALL.
			saidRaw, err := os.ReadFile(said)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			for _, want := range tc.said {
				if !strings.Contains(string(saidRaw), want) {
					t.Errorf("the block said %q, want it to say %q", saidRaw, want)
				}
			}

			for _, not := range tc.unsaid {
				if strings.Contains(string(saidRaw), not) {
					t.Errorf("the block said %q, which must not say %q", saidRaw, not)
				}
			}

			if len(tc.said) == 0 && len(saidRaw) > 0 {
				t.Errorf("the block said %q, want nothing", saidRaw)
			}

			// A LAST LINE WITH NO NEWLINE, as a run ended mid-write leaves, is said too.
			if tc.status == "124" && !strings.Contains(string(saidRaw), "not persisted .kube: fail") {
				t.Errorf("the block dropped a last line with no newline: %q", saidRaw)
			}
		})
	}
}

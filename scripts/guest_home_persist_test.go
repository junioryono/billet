package scripts_test

import (
	"cmp"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// THE HOME'S PERSISTED DIRECTORIES ARE LINKED AS THE ACCOUNT, ONLY WHEN THE HOST NAMES THEM,
// WITHIN A BOUND THE START NEVER WAITS PAST (#1339): no key asks nothing of billet, a read that
// got no answer is asked again after a fresh token, and billet runs under timeout through
// setpriv as runner with an environment built from nothing, in the background into a file,
// the list as the host wrote it. Each whole line billet wrote is said, a line cut short is
// said as cut short, and what its status proves is said after them; a run that never ends is
// waited for only to the limit. The start signals nothing itself, by any kill but kill -0,
// and the workspace's branch goes on. Nothing here touches the home: billet holds it to its
// mount.
func TestTheWorkspaceLinksItsHomesPersistedDirectoriesAsItsAccount(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_PERSIST")

	const list = `[".aws/sso"]`

	runAt := func(bound string) string {
		return "timeout -k 5 " + bound + " setpriv --reuid=runner --regid=runner --init-groups --inh-caps=-all -- " +
			"env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin BILLET guest home persist " +
			"--entries " + list
	}

	run := runAt("1")

	const (
		ended   = "billet was ended before it finished"
		unseen  = "billet was not seen to end"
		failed  = "billet ended with status"
		cut     = "cut short, so it says nothing of its entry: not persisted .kube: fail"
		linked  = "billet-agent: persisted .aws/sso"
		unknown = "with no whole line above is unknown"
	)

	for _, tc := range []struct {
		name string
		// persist is what the metadata says, "" for no such key and "?-" a read that got no
		// answer first; status is what timeout ends with, "stuck" for a run that never ends.
		persist, status string
		// bound is BILLET_PERSIST_BOUND, "1" when empty.
		bound string
		calls []string
		// said are lines the block logs, in this order; unsaid are words it must not log.
		said, unsaid []string
	}{
		{name: "no list", calls: []string{"fetch home-persist"}},
		{name: "a list", persist: list, status: "0", calls: []string{"fetch home-persist", run},
			said:   []string{linked, "billet-agent: not persisted .config/gcloud: link_in_path"},
			unsaid: []string{unknown, cut, "of no entry"}},
		{name: "a read that got no answer, then the list", persist: "?-" + list, status: "0",
			calls: []string{"fetch home-persist", "remint", "fetch home-persist", run},
			said:  []string{linked}, unsaid: []string{unknown}},
		{name: "a billet that refuses", persist: list, status: "1", calls: []string{"fetch home-persist", run},
			said: []string{"billet said, of no entry: billet guest home persist: the home is not mounted",
				failed + " 1", unknown},
			unsaid: []string{ended, unseen, "billet-agent: billet guest home persist"}},
		{name: "a bound that is no decimal number of seconds is the default", persist: list, status: "0", bound: "060",
			calls: []string{"fetch home-persist", runAt("60")}, said: []string{linked}, unsaid: []string{unknown}},
		{name: "a bound in another unit is the default", persist: list, status: "0", bound: "1m",
			calls: []string{"fetch home-persist", runAt("60")}, said: []string{linked}, unsaid: []string{unknown}},
		{name: "a billet timeout ended", persist: list, status: "124", calls: []string{"fetch home-persist", run},
			said:   []string{linked, cut, ended + " (status 124)", unknown},
			unsaid: []string{unseen, failed, "billet-agent: not persisted .kube"}},
		{name: "a billet timeout killed", persist: list, status: "137", calls: []string{"fetch home-persist", run},
			said:   []string{linked, cut, ended + " (status 137)", unknown},
			unsaid: []string{unseen, failed, "billet-agent: not persisted .kube"}},
		{name: "a billet that never ends", persist: list, status: "stuck",
			calls: []string{"fetch home-persist", run}, said: []string{linked, unseen, unknown},
			unsaid: []string{ended, failed, "cut short"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			kills := filepath.Join(dir, "kills")
			billet := filepath.Join(dir, "billet")
			release := filepath.Join(dir, "release")
			gone := filepath.Join(dir, "gone")
			sleeps := filepath.Join(dir, "sleeps")

			// AN EXECUTABLE AT GUEST_BILLET, which the block only tests for: timeout's stand-in
			// below is what records the call.
			if err := os.WriteFile(billet, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.Chmod(billet, 0o700); err != nil {
				t.Fatal(err)
			}

			// A STUCK RUN ENDS ONLY WHEN THE TEST LETS IT, never by the block's hand, and is seen to
			// have ended before its directory goes.
			if tc.status == "stuck" {
				t.Cleanup(func() {
					if err := os.WriteFile(release, nil, 0o600); err != nil {
						t.Errorf("release the stuck run: %v", err)

						return
					}

					for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
						if _, err := os.Lstat(gone); err == nil {
							return
						}

						time.Sleep(20 * time.Millisecond)
					}

					t.Error("the stuck run did not end once released")
				})
			}

			script := `set -euo pipefail
log() { echo "billet-agent: $*" >>"$SAID"; }
remint() {
	echo remint >>"$CALLS"
	: >"$REMINTED"
}
sleep() {
	echo "sleep $*" >>"$SLEEPS"
	# A STUCK STAND-IN HAS WRITTEN ITS LINE BEFORE THE FIRST POLL IS COUNTED, however slowly a
	# loaded machine starts it.
	if [ "$STATUS" = stuck ]; then
		local i=0
		while [ ! -e "$READY" ] && [ "$i" -lt 500 ]; do command sleep 0.01; i=$((i + 1)); done
	fi
	command sleep 0.02
}
kill() {
	echo "kill $*" >>"$KILLS"
	command kill "$@"
}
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
	0) printf 'persisted .aws/sso\nnot persisted .config/gcloud: link_in_path\n' ;;
	1) echo "billet guest home persist: the home is not mounted" >&2 ;;
	124 | 137) printf 'persisted .aws/sso\nnot persisted .kube: fail' ;;
	stuck)
		echo "persisted .aws/sso"
		: >"$READY"
		while [ ! -e "$RELEASE" ]; do command sleep 0.05; done
		: >"$GONE"
		;;
	esac
	[ "$STATUS" = stuck ] || return "$STATUS"
}
` + block + `
persist_home
echo after >>"$CALLS"
`

			// AN INDEPENDENT DEADLINE: a start that waits on the run is a failure here, never a
			// test that hangs, and a stand-in still holding the output is not waited for either.
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			said := filepath.Join(dir, "said")
			out := filepath.Join(dir, "run", "persist.out")
			cmd := exec.CommandContext(ctx, "bash", "-c", script)
			cmd.WaitDelay = 5 * time.Second
			cmd.Env = append(os.Environ(), "CALLS="+calls, "SAID="+said, "PERSIST="+tc.persist, "STATUS="+tc.status,
				"GUEST_BILLET="+billet, "REMINTED="+filepath.Join(dir, "reminted"), "BILLET_PERSIST_OUT="+out,
				"BILLET_PERSIST_BOUND="+cmp.Or(tc.bound, "1"), "RELEASE="+release, "KILLS="+kills, "GONE="+gone,
				"SLEEPS="+sleeps, "READY="+filepath.Join(dir, "ready"))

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

			// A RUN THAT NEVER ENDS IS WAITED FOR PAST timeout'S BOUND AND ITS KILL'S GRACE (1 and
			// 5 seconds here), to the limit of 15 past the bound, a poll a second.
			if tc.status == "stuck" {
				raw, err := os.ReadFile(sleeps)
				if err != nil {
					t.Fatal(err)
				}

				if n := strings.Count(string(raw), "sleep 1\n"); n != 16 {
					t.Errorf("the start polled a run that never ends %d times, want 16", n)
				}
			}

			// THE START SIGNALS NOTHING: every kill it ran only asks whether a pid is there.
			if raw, err := os.ReadFile(kills); err == nil {
				for _, k := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
					if !strings.HasPrefix(k, "kill -0 ") {
						t.Errorf("the start signalled: %q", k)
					}
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			// NOTHING SAID IS NO FILE AT ALL.
			saidRaw, err := os.ReadFile(said)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			text := string(saidRaw)

			// IN THEIR ORDER: what billet said, then what its status proves of it.
			at := 0

			for _, want := range tc.said {
				i := strings.Index(text[at:], want)
				if i < 0 {
					t.Errorf("the block said %q, want %q after what came before it", text, want)

					break
				}

				at += i + len(want)
			}

			for _, not := range tc.unsaid {
				if strings.Contains(text, not) {
					t.Errorf("the block said %q, which must not say %q", text, not)
				}
			}

			if len(tc.said) == 0 && len(saidRaw) > 0 {
				t.Errorf("the block said %q, want nothing", saidRaw)
			}
		})
	}
}

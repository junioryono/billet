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

// THE HOME'S PERSISTED DIRECTORIES ARE LINKED AS THE ACCOUNT, ONLY WHEN THE HOST NAMES THEM,
// WITHIN A BOUND (#1339): no key asks nothing of billet, a read that got no answer is asked
// again after a fresh token, billet runs through setpriv as runner with an environment built
// from nothing, in the background into a file, the list as the host wrote it, and a refusal
// or a billet that never ends is said, every line it wrote first, while the workspace's
// branch goes on past the bound. Nothing here touches the home itself: billet holds it to
// its mount.
func TestTheWorkspaceLinksItsHomesPersistedDirectoriesAsItsAccount(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_PERSIST")

	const list = `[".aws/sso"]`

	run := "setpriv --reuid=runner --regid=runner --init-groups --inh-caps=-all -- env -i " +
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin BILLET guest home persist --entries " + list

	for _, tc := range []struct {
		name string
		// persist is what the metadata says, "" for no such key and "?-" a read that got no
		// answer first; status is what billet ends with, "hang" for a billet that never ends.
		persist, status string
		calls           []string
		said            string
	}{
		{name: "no list", calls: []string{"fetch home-persist"}},
		{name: "a list", persist: list, status: "0", calls: []string{"fetch home-persist", run},
			said: "persisted .aws/sso"},
		{name: "a read that got no answer, then the list", persist: "?-" + list, status: "0",
			calls: []string{"fetch home-persist", "remint", "fetch home-persist", run}, said: "persisted .aws/sso"},
		{name: "a billet that refuses", persist: list, status: "1", calls: []string{"fetch home-persist", run},
			said: "the home is not mounted"},
		{name: "a billet that never ends", persist: list, status: "hang", calls: []string{"fetch home-persist", run},
			said: "persisted .aws/sso\nbillet-agent: the directories the owner's home persists were not all linked " +
				"within the bound"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			billet := filepath.Join(dir, "billet")

			// AN EXECUTABLE AT GUEST_BILLET, which the block only tests for: timeout's stand-in
			// below is what records the call.
			if err := os.WriteFile(billet, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			if err := os.Chmod(billet, 0o700); err != nil {
				t.Fatal(err)
			}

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
setpriv() {
	echo "setpriv ${*//$GUEST_BILLET/BILLET}" >>"$CALLS"
	case "$STATUS" in
	0) echo "persisted .aws/sso" ;;
	1) echo "billet guest home persist: the home is not mounted" >&2 ;;
	hang)
		echo "persisted .aws/sso"
		while :; do command sleep 0.01; done
		;;
	esac
	return "$STATUS"
}
` + block + `
persist_home
echo after >>"$CALLS"
`

			said := filepath.Join(dir, "said")
			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			out := filepath.Join(dir, "run", "persist.out")
			cmd.Env = append(os.Environ(), "CALLS="+calls, "SAID="+said, "PERSIST="+tc.persist, "STATUS="+tc.status,
				"GUEST_BILLET="+billet, "REMINTED="+filepath.Join(dir, "reminted"), "BILLET_PERSIST_OUT="+out)

			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the block failed the workspace's branch: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			got := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if want := append(slices.Clone(tc.calls), "after"); !slices.Equal(got, want) {
				t.Errorf("the block did %q, want %q", got, want)
			}

			// ITS OUTCOME'S FILE IS GONE, read whole.
			if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the outcome's file is left: %v", err)
			}

			// NOTHING SAID IS NO FILE AT ALL.
			saidRaw, err := os.ReadFile(said)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}

			if !strings.Contains(string(saidRaw), tc.said) {
				t.Errorf("the block said %q, want it to say %q", saidRaw, tc.said)
			}

			if tc.said == "" && len(saidRaw) > 0 {
				t.Errorf("the block said %q, want nothing", saidRaw)
			}
		})
	}
}

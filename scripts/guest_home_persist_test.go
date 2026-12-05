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

// THE HOME'S PERSISTED DIRECTORIES ARE LINKED AS THE ACCOUNT, ONLY WHEN THE HOST NAMES THEM AND
// THE HOME IS MOUNTED (#1339): no key asks nothing of the home or of billet, a home said and
// not mounted links nothing, a read that got no answer is asked again after a fresh token,
// and a link that fails is said while the workspace's branch goes on. billet is run through
// setpriv as runner with an environment built from nothing, the list as the host wrote it.
func TestTheWorkspaceLinksItsHomesPersistedDirectoriesAsItsAccount(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_HOME") + "\n" + agentBlock(t, "BILLET_GUEST_WORKSPACE_PERSIST")

	const list = `[".aws/sso"]`

	setpriv := "setpriv --reuid=runner --regid=runner --init-groups --inh-caps=-all -- env -i " +
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin BILLET guest home persist --entries " + list

	for _, tc := range []struct {
		name string
		// persist and home are what the metadata says, "" for no such key and "?-" a read
		// that got no answer first; fstype is what the kernel names the home's directory.
		persist, home, fstype string
		// fails is a billet that refuses.
		fails bool
		calls []string
		said  string
	}{
		{name: "no list", home: "cephfs", fstype: "ceph", calls: []string{"fetch home-persist"}},
		{name: "a list and a mounted home", persist: list, home: "cephfs", fstype: "ceph",
			calls: []string{"fetch home-persist", "fetch home", "stat -f -c %T /var/lib/billet/home", setpriv},
			said:  "persisted .aws/sso"},
		{name: "a list and a mounted nfs home", persist: list, home: "nfs", fstype: "nfs",
			calls: []string{"fetch home-persist", "fetch home", "stat -f -c %T /var/lib/billet/home", setpriv},
			said:  "persisted .aws/sso"},
		{name: "a list and a home not mounted", persist: list, home: "cephfs", fstype: "ext2/ext3",
			calls: []string{"fetch home-persist", "fetch home", "stat -f -c %T /var/lib/billet/home"},
			said:  "none of the directories it persists is linked"},
		{name: "a list and no home said", persist: list,
			calls: []string{"fetch home-persist", "fetch home"},
			said:  "none of the directories it persists is linked"},
		{name: "a read that got no answer, then the list", persist: "?-" + list, home: "cephfs", fstype: "ceph",
			calls: []string{"fetch home-persist", "remint", "fetch home-persist", "fetch home",
				"stat -f -c %T /var/lib/billet/home", setpriv},
			said: "persisted .aws/sso"},
		{name: "a billet that refuses", persist: list, home: "cephfs", fstype: "ceph", fails: true,
			calls: []string{"fetch home-persist", "fetch home", "stat -f -c %T /var/lib/billet/home", setpriv},
			said:  "were not linked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			billet := filepath.Join(dir, "billet")

			// AN EXECUTABLE AT GUEST_BILLET, which the block only tests for: setpriv's stand-in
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
sleep() { :; }
stat() {
	echo "stat $*" >>"$CALLS"
	echo "$FSTYPE"
}
fetch() {
	echo "fetch $1" >>"$CALLS"
	local value
	case "$1" in
	home) value=$HOME_KIND ;;
	home-persist) value=$PERSIST ;;
	*) return 3 ;;
	esac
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
	if [ -n "$FAILS" ]; then
		echo "billet guest home persist: the home is not mounted" >&2
		return 1
	fi
	echo "persisted .aws/sso"
}
` + block + `
persist_home
echo after >>"$CALLS"
`

			fails := ""
			if tc.fails {
				fails = "1"
			}

			said := filepath.Join(dir, "said")
			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "SAID="+said, "HOME_KIND="+tc.home, "FSTYPE="+tc.fstype,
				"PERSIST="+tc.persist, "FAILS="+fails, "GUEST_BILLET="+billet, "REMINTED="+filepath.Join(dir, "reminted"))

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

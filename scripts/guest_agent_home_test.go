package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// THE OWNER'S HOME IS TAKEN AS MOUNTED ONLY WHEN THE HOST SAID ONE COMES AND THE KERNEL
// NAMES ITS FILESYSTEM (#513): a home said and not mounted is missing, which starts no
// agent; no home said is none, and nothing is asked of the directory.
func TestTheWorkspaceAgentChecksItsHomeIsMounted(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_HOME")

	for _, tc := range []struct {
		name string
		// home is what the metadata says for home, "" for no such key and "?-" a read
		// that got no answer first; fstype is what the kernel names the directory's.
		home, fstype string
		want         string
		calls        []string
	}{
		{name: "no home", want: "", calls: []string{"fetch home"}},
		{name: "a mounted home", home: "cephfs", fstype: "ceph", want: "1",
			calls: []string{"fetch home", "stat -f -c %T /var/lib/billet/home"}},
		{name: "a home not mounted", home: "cephfs", fstype: "ext2/ext3", want: "missing",
			calls: []string{"fetch home", "stat -f -c %T /var/lib/billet/home"}},
		{name: "a home of a kind this guest does not mount", home: "nfs", fstype: "ceph", want: "missing",
			calls: []string{"fetch home", "stat -f -c %T /var/lib/billet/home"}},
		{name: "a directory the kernel could not read", home: "cephfs", fstype: "!", want: "missing",
			calls: []string{"fetch home", "stat -f -c %T /var/lib/billet/home"}},
		{name: "a read that got no answer, then the answer", home: "?-cephfs", fstype: "ceph", want: "1",
			calls: []string{"fetch home", "remint", "fetch home", "stat -f -c %T /var/lib/billet/home"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")

			script := `set -euo pipefail
log() { echo "billet-agent: $*" >&2; }
remint() {
	echo remint >>"$CALLS"
	: >"$REMINTED"
}
sleep() { :; }
stat() {
	echo "stat $*" >>"$CALLS"
	[ "$FSTYPE" != '!' ] || return 1
	echo "$FSTYPE"
}
fetch() {
	echo "fetch $1" >>"$CALLS"
	[ "$1" = home ] || return 3
	local value=$HOME_KIND
	case "$value" in
	'?-'*)
		[ -e "$REMINTED" ] || return 1
		value=${value#'?-'}
		;;
	esac
	[ -n "$value" ] || return 3
	printf '%s' "$value"
}
` + block + `
check_home
echo "home=$workspace_home" >>"$CALLS"
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "HOME_KIND="+tc.home, "FSTYPE="+tc.fstype,
				"REMINTED="+filepath.Join(dir, "reminted"))

			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the block failed the workspace's branch: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			got := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if want := append(slices.Clone(tc.calls), "home="+tc.want); !slices.Equal(got, want) {
				t.Errorf("the block did %v, want %v", got, want)
			}
		})
	}
}

// THE CODING AGENT STARTS ONLY WHERE THE IMAGE CARRIES IT, THE HOST NAMED ITS WORKSPACE AND
// ANY HOME SAID IS MOUNTED (#1151), through billet's own command, in the checkout, on the
// conversation the host names; and one that does not start costs the workspace nothing.
func TestTheWorkspaceAgentStartsTheCodingAgentOnlyWhereItCan(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_AGENT")

	const conversation = "550e8400-e29b-41d4-a716-446655440000"

	start := "billet guest agent start --checkout /work/acme/web --name feature-x"

	for _, tc := range []struct {
		name                     string
		home, name_, conv        string
		noAgent, noBillet, fails bool
		calls                    []string
	}{
		{name: "a new conversation with its home", home: "1", name_: "feature-x",
			calls: []string{"fetch workspace-name", "fetch agent-conversation", start + " --home"}},
		{name: "a resumed conversation", home: "1", name_: "feature-x", conv: conversation,
			calls: []string{"fetch workspace-name", "fetch agent-conversation",
				start + " --home --conversation " + conversation}},
		{name: "no home configured", name_: "feature-x",
			calls: []string{"fetch workspace-name", "fetch agent-conversation", start}},
		{name: "a home said and not mounted", home: "missing", name_: "feature-x"},
		{name: "no name from the host", home: "1", calls: []string{"fetch workspace-name"}},
		{name: "no agent in the image", home: "1", name_: "feature-x", noAgent: true},
		{name: "no billet in the guest", home: "1", name_: "feature-x", noBillet: true},
		{name: "an agent that does not start", home: "1", name_: "feature-x", fails: true,
			calls: []string{"fetch workspace-name", "fetch agent-conversation", start + " --home"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")

			billet := filepath.Join(dir, "billet")
			if !tc.noBillet {
				program := "#!/bin/sh\necho \"billet $*\" >>\"$CALLS\"\nexit \"$FAILS\"\n"
				if err := forkSafeWriteFile(billet, []byte(program), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			claude := filepath.Join(dir, "claude")
			if !tc.noAgent {
				if err := forkSafeWriteFile(claude, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			script := `set -euo pipefail
log() { echo "billet-agent: $*" >&2; }
remint() { echo remint >>"$CALLS"; }
sleep() { :; }
fetch() {
	echo "fetch $1" >>"$CALLS"
	case "$1" in
	workspace-name) [ -n "$NAME" ] || return 3; printf '%s' "$NAME" ;;
	agent-conversation) [ -n "$CONV" ] || return 3; printf '%s' "$CONV" ;;
	*) return 3 ;;
	esac
}
workspace_checkout=/work/acme/web
workspace_home=$HOME_STATE
` + block + `
start_agent
echo after >>"$CALLS"
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "NAME="+tc.name_, "CONV="+tc.conv, "HOME_STATE="+tc.home,
				"GUEST_BILLET="+billet, "BILLET_AGENT_CLAUDE="+claude,
				"FAILS="+map[bool]string{false: "0", true: "1"}[tc.fails])

			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the block failed the workspace's branch: %v\n%s", err, out)
			}

			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}

			got := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if want := append(slices.Clone(tc.calls), "after"); !slices.Equal(got, want) {
				t.Errorf("the block did %v, want %v", got, want)
			}
		})
	}
}

// THE HOME IS CHECKED AFTER THE CHECKOUT IS MOUNTED, AND THE AGENT STARTED LAST OF WHAT A
// WORKSPACE STARTS, after its terminal and its preview URLs, so an agent that fails costs
// its owner nothing else: each called once, in that order, in the workspace's branch.
func TestTheCodingAgentStartsLastInTheWorkspacesBranch(t *testing.T) {
	t.Parallel()

	// THE WORKSPACE'S BRANCH ALONE, from where the guest learns it is one.
	_, workspace, found := strings.Cut(agentBlock(t, "BILLET_AGENT_WORKSPACE"), `"$workload" = workspace ]`)
	if !found {
		t.Fatal("the guest agent no longer branches on a workspace's workload")
	}

	order := []string{"mount_checkout", "check_home", "place_secrets", "start_browser_engine",
		"BILLET_GUEST_WORKSPACE_PREVIEWS", "start_agent", "exit 0"}

	var calls []string

	for _, line := range strings.Split(workspace, "\n") {
		line = strings.TrimSpace(line)
		for _, name := range order {
			if line == name || line == "if ! "+name+"; then" || line == name+";" {
				calls = append(calls, name)
			}
		}
	}

	want := []string{"mount_checkout", "check_home", "place_secrets", "start_browser_engine", "start_agent", "exit 0"}
	if !slices.Equal(calls, want) {
		t.Errorf("the workspace's branch calls %v, want %v", calls, want)
	}

	// THE PREVIEWS ARE WRITTEN BEFORE THE AGENT STARTS.
	previews := strings.Index(workspace, "previews_dir=")
	agent := strings.LastIndex(workspace, "\nstart_agent")

	if previews < 0 || agent < 0 || agent < previews {
		t.Error("the coding agent is not started after the preview URLs are written")
	}
}

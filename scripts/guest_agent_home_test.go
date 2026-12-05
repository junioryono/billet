package scripts_test

import (
	"bytes"
	"encoding/json"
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
		{name: "a mounted nfs home", home: "nfs", fstype: "nfs", want: "1",
			calls: []string{"fetch home", "stat -f -c %T /var/lib/billet/home"}},
		{name: "an nfs home said and a cephfs one mounted", home: "nfs", fstype: "ceph", want: "missing",
			calls: []string{"fetch home", "stat -f -c %T /var/lib/billet/home"}},
		{name: "a cephfs home said and an nfs one mounted", home: "cephfs", fstype: "nfs", want: "missing",
			calls: []string{"fetch home", "stat -f -c %T /var/lib/billet/home"}},
		{name: "a home of a kind this guest does not mount", home: "smb", fstype: "smb2", want: "missing",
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
// ANY HOME SAID IS MOUNTED (#1151), through a unit of its own whose tmux server outlives
// the agent, given a request of root's naming the checkout, the workspace and the
// conversation the host names; and one that does not start costs the workspace nothing.
func TestTheWorkspaceAgentStartsTheCodingAgentOnlyWhereItCan(t *testing.T) {
	t.Parallel()

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_AGENT")

	const conversation = "550e8400-e29b-41d4-a716-446655440000"

	start := "systemctl restart --no-block billet-guest-coding-agent.service"
	fetches := []string{"check home", "fetch workspace-name", "fetch agent-conversation", start}

	resumed := []string{"check home", "fetch workspace-name", "fetch agent-conversation", "fetch agent-resume", start}

	// A BEGUN CONVERSATION ASKS WHETHER A SCHEDULED RUN GAVE IT A TASK (#1321); a resumed one
	// was asked when it began.
	withConversation := []string{"check home", "fetch workspace-name", "fetch agent-conversation", "fetch agent-resume",
		"fetch agent-prompt", start}
	withTask := []string{"check home", "fetch workspace-name", "fetch agent-conversation", "fetch agent-resume",
		"fetch agent-prompt", "fetch agent-permission-mode", start}

	for _, tc := range []struct {
		name                      string
		home, name_, conv, resume string
		prompt, mode              string
		noAgent, noBillet, fails  bool
		// stuck leaves a request no rm removes, a directory holding a file.
		stuck   bool
		calls   []string
		request string
	}{
		{name: "a new conversation with its home", home: "1", name_: "feature-x", calls: fetches,
			request: `{"checkout":"/work/acme/web","name":"feature-x","home":true}`},
		{name: "a new conversation under billet's id", home: "1", name_: "feature-x", conv: conversation,
			calls:   withConversation,
			request: `{"checkout":"/work/acme/web","name":"feature-x","conversation":"` + conversation + `","home":true}`},
		{name: "a scheduled run's task", home: "1", name_: "feature-x", conv: conversation,
			prompt: "Fix it \"now\"\n\t-- please", mode: "acceptEdits", calls: withTask,
			request: `{"checkout":"/work/acme/web","name":"feature-x","conversation":"` + conversation +
				`","home":true,"prompt":"Fix it \"now\"\n\t-- please","permission_mode":"acceptEdits"}`},
		{name: "a task ending in a block, its newlines kept", home: "1", name_: "feature-x", conv: conversation,
			prompt: "Apply this:\n```\nx\n```\n\n", calls: withTask,
			request: `{"checkout":"/work/acme/web","name":"feature-x","conversation":"` + conversation +
				`","home":true,"prompt":"Apply this:\n` + "```" + `\nx\n` + "```" + `\n\n"}`},
		{name: "a resumed conversation", home: "1", name_: "feature-x", conv: conversation, resume: "1",
			calls: resumed,
			request: `{"checkout":"/work/acme/web","name":"feature-x","conversation":"` + conversation +
				`","resume":true,"home":true}`},
		{name: "no home configured", name_: "feature-x", calls: fetches,
			request: `{"checkout":"/work/acme/web","name":"feature-x"}`},
		{name: "a home said and not mounted", home: "missing", name_: "feature-x", calls: []string{"check home"}},
		{name: "no name from the host", home: "1", calls: []string{"check home", "fetch workspace-name"}},
		{name: "no agent in the image", home: "1", name_: "feature-x", noAgent: true},
		{name: "no billet in the guest", home: "1", name_: "feature-x", noBillet: true},
		{name: "a unit that does not start", home: "1", name_: "feature-x", fails: true, calls: fetches,
			request: `{"checkout":"/work/acme/web","name":"feature-x","home":true}`},
		{name: "an earlier request that cannot be removed", home: "1", name_: "feature-x", stuck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			request := filepath.Join(dir, "agent-start.json")

			if tc.stuck {
				if err := os.MkdirAll(filepath.Join(request, "held"), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			billet := filepath.Join(dir, "billet")
			if !tc.noBillet {
				if err := forkSafeWriteFile(billet, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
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
systemctl() {
	echo "systemctl $*" >>"$CALLS"
	return "$FAILS"
}
fetch() {
	echo "fetch $1" >>"$CALLS"
	case "$1" in
	workspace-name) [ -n "$NAME" ] || return 3; printf '%s' "$NAME" ;;
	agent-conversation) [ -n "$CONV" ] || return 3; printf '%s' "$CONV" ;;
	agent-resume) [ -n "$RESUME" ] || return 3; printf '%s' "$RESUME" ;;
	agent-prompt) [ -n "$PROMPT" ] || return 3; printf '%s' "$PROMPT" ;;
	agent-permission-mode) [ -n "$MODE" ] || return 3; printf '%s' "$MODE" ;;
	*) return 3 ;;
	esac
}
check_home() {
	echo "check home" >>"$CALLS"
	workspace_home=$HOME_STATE
}
workspace_checkout=/work/acme/web
workspace_home=
` + block + `
start_agent
echo after >>"$CALLS"
`

			cmd := exec.CommandContext(t.Context(), "bash", "-c", script)
			cmd.Env = append(os.Environ(), "CALLS="+calls, "NAME="+tc.name_, "CONV="+tc.conv, "RESUME="+tc.resume, "PROMPT="+tc.prompt, "MODE="+tc.mode,
				"HOME_STATE="+tc.home,
				"GUEST_BILLET="+billet, "BILLET_AGENT_CLAUDE="+claude, "BILLET_AGENT_REQUEST="+request,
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

			written, err := os.ReadFile(request)

			switch {
			case tc.request == "" && err == nil:
				t.Errorf("a start that should not happen wrote a request: %s", written)
			case tc.request != "" && (err != nil || strings.TrimSpace(compactJSON(t, written)) != tc.request):
				t.Errorf("the request is %s (%v), want %s", written, err, tc.request)
			}
		})
	}
}

// compactJSON is raw as one line of JSON.
func compactJSON(t *testing.T, raw []byte) string {
	t.Helper()

	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		t.Fatalf("the request is not JSON: %s", raw)
	}

	return b.String()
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

	order := []string{"mount_checkout", "check_home", "clone_checkout", "fork_checkout", "place_secrets",
		"persist_home", "start_browser_engine", "BILLET_GUEST_WORKSPACE_PREVIEWS", "start_agent", "exit 0"}

	var calls []string

	for _, line := range strings.Split(workspace, "\n") {
		line = strings.TrimSpace(line)
		for _, name := range order {
			if line == name || line == "if ! "+name+"; then" || line == name+";" {
				calls = append(calls, name)
			}
		}
	}

	want := []string{"mount_checkout", "clone_checkout", "fork_checkout", "place_secrets", "persist_home",
		"start_browser_engine", "start_agent", "exit 0"}
	if !slices.Equal(calls, want) {
		t.Errorf("the workspace's branch calls %v, want %v", calls, want)
	}

	// THE PREVIEWS ARE WRITTEN BEFORE THE AGENT STARTS.
	previews := strings.Index(workspace, "previews_dir=")
	agent := strings.LastIndex(workspace, "\nstart_agent")

	if previews < 0 || agent < 0 || agent < previews {
		t.Error("the coding agent is not started after the preview URLs are written")
	}

	// A REQUEST LEFT FROM BEFORE IS CLEARED before the clone, the first thing of the
	// owner's the branch runs.
	cleared := strings.Index(workspace, `rm -f "${BILLET_AGENT_REQUEST:-/run/billet/agent-start.json}"`)
	cloned := strings.Index(workspace, "\nclone_checkout")

	if cleared < 0 || cloned < 0 || cleared > cloned {
		t.Error("the workspace's branch does not clear an earlier agent request before it clones the checkout")
	}
}

// THE CODING AGENT'S TMUX OUTLIVES THE GUEST'S AGENT (#1151): its start runs in a unit of
// its own that remains once the start returns, so systemd keeps the tmux server in that
// unit's cgroup rather than ending it with the agent's; and the unit reads the request at
// the path the agent writes it to.
func TestTheCodingAgentRunsInAUnitOfItsOwnThatRemains(t *testing.T) {
	t.Parallel()

	build := readScriptFile(t, "build-guest-image.sh")

	_, unit, found := strings.Cut(build, `"$rootfs/etc/systemd/system/billet-guest-coding-agent.service" <<'UNIT'`)
	if !found {
		t.Fatal("the image installs no billet-guest-coding-agent.service")
	}

	unit, _, _ = strings.Cut(unit, "\nUNIT\n")

	// ITS RELOAD IS ITS SUPERVISOR'S RESTART (#1391), of the attempt the supervisor names.
	for _, line := range []string{"Type=oneshot", "RemainAfterExit=yes",
		"ExecStart=/usr/libexec/billet/billet guest agent start --request /run/billet/agent-start.json",
		"ExecReload=/usr/libexec/billet/billet guest agent start --request /run/billet/agent-start.json " +
			"--restart /run/billet/agent-restart"} {
		if !strings.Contains(unit, "\n"+line+"\n") {
			t.Errorf("the coding agent's unit does not say %q:\n%s", line, unit)
		}
	}

	if strings.Contains(unit, "[Install]") {
		t.Error("the coding agent's unit is enabled; only a workspace's agent starts it")
	}

	block := agentBlock(t, "BILLET_GUEST_WORKSPACE_AGENT")
	if !strings.Contains(block, "${BILLET_AGENT_REQUEST:-/run/billet/agent-start.json}") ||
		!strings.Contains(block, "systemctl restart --no-block billet-guest-coding-agent.service") {
		t.Error("the agent does not hand the unit its request at the unit's path")
	}
}

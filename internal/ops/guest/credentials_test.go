package guest

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/agentguest"
	"github.com/junioryono/billet/internal/guestsecrets"
)

// A HOME IS UNMOUNTED BY ITS COMMAND, AND MOUNTED BY NOTHING BUT THE RECEIVER: the
// command that read one from the metadata service is gone (ADR-043).
func TestHomeOnlyUnmounts(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"home"}, {"home", "mount", "--target", t.TempDir()}} {
		env, _, _ := testEnv()
		if err := Run(t.Context(), env, args); err == nil || !strings.Contains(err.Error(), "home unmount") {
			t.Errorf("billet guest %v answered %v, want its usage", args, err)
		}
	}

	for _, args := range [][]string{{"model-credential", "--format", "api-key"}} {
		env, _, _ := testEnv()
		if err := Run(t.Context(), env, args); err == nil || !strings.Contains(err.Error(), "usage: billet guest") {
			t.Errorf("billet guest %v answered %v; the MMDS key helper is gone", args, err)
		}
	}
}

// THE RECEIVER'S HOME HANDLER REFUSES A DOCUMENT THE RULES REFUSE BEFORE ANYTHING IS
// MOUNTED, and says so without quoting it.
func TestTheHomeHandlerRefusesWhatTheRulesRefuse(t *testing.T) {
	t.Parallel()

	var logged bytes.Buffer

	handle := mountHome(agentguest.HomeOwner{UID: 1001, GID: 1001}, slog.New(slog.NewTextHandler(&logged, nil)))

	for name, doc := range map[string]string{
		"not json":      "{",
		"no kind":       `{"cephfs":{"fsid":"x"}}`,
		"an empty home": `{"kind":"cephfs"}`,
		"a bad key":     `{"kind":"cephfs","cephfs":{"fsid":"3ca15a40-d93c-4e23-8289-ff75d0d39b85","monitors":["10.0.0.1:3300"],"fs":"homes","path":"/volumes/g/h/x","entity":"e","key":"SECRET-NOT-A-KEY"}}`,
	} {
		got := handle([]byte(doc))
		if got.Outcome != guestsecrets.HomeRefused || got.Reason != guestsecrets.HomeReasonRules {
			t.Errorf("%s: answered %+v, want refused for its rules", name, got)
		}
	}

	if strings.Contains(logged.String(), "SECRET-NOT-A-KEY") {
		t.Errorf("the refusal logged the document: %s", logged.String())
	}
}

// THE RECEIVER MOUNTS A HOME IT IS HANDED (#513): its handlers carry the home's as well
// as the set's, so a home pushed to a guest of this billet is never answered as one this
// guest mounts none of, which its node would read as a golden to build again.
func TestTheReceiverHandsAHomeToItsMount(t *testing.T) {
	t.Parallel()

	h := receiverHandlers(&guestsecrets.Store{UID: 1001, GID: 1001}, slog.New(slog.DiscardHandler))
	if h.Set == nil || h.Home == nil {
		t.Fatalf("the receiver's handlers are %+v, want a set's and a home's", h)
	}

	if got := h.Home([]byte(`{"kind":"nfs"}`)); got.Outcome != guestsecrets.HomeRefused ||
		got.Reason != guestsecrets.HomeReasonRules {
		t.Errorf("the receiver's home handler answered %+v to a home it refuses, want its rules'", got)
	}
}

// A START'S REQUEST IS READ ONLY FROM A FILE ROOT ALONE MAY WRITE, as one request.
func TestAnAgentsRequestIsRootsAlone(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "agent-start.json")
	if err := os.WriteFile(path, []byte(`{"checkout":"/work/a/b","name":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	var c agentStartConfig

	err := readAgentRequest(path, &c)

	switch {
	case os.Geteuid() != 0 && (err == nil || !strings.Contains(err.Error(), "root alone may write")):
		t.Errorf("a request of another account's was read: %v", err)
	case os.Geteuid() == 0 && (err != nil || c.checkout != "/work/a/b" || c.name != "x"):
		t.Errorf("root's request read as %+v, %v", c, err)
	}

	if err := readAgentRequest(filepath.Join(t.TempDir(), "none"), &c); err == nil {
		t.Error("a request that is not there was read")
	}

	// A LINK TO A REQUEST IS NO REQUEST: only the path the agent writes is read.
	link := filepath.Join(t.TempDir(), "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}

	// REFUSED AS A LINK, before any question of whose the file it leads to is.
	if err := readAgentRequest(link, &c); err == nil || strings.Contains(err.Error(), "root alone may write") {
		t.Errorf("a request behind a link was not refused as a link: %v", err)
	}

	for label, c := range map[string]struct {
		uid  uint32
		mode fs.FileMode
		ok   bool
	}{
		"root's, 0644":           {0, 0o644, true},
		"root's, 0600":           {0, 0o600, true},
		"another's":              {1001, 0o644, false},
		"root's, group-writable": {0, 0o664, false},
		"root's, world-writable": {0, 0o646, false},
		"root's directory":       {0, fs.ModeDir | 0o755, false},
		"root's FIFO":            {0, fs.ModeNamedPipe | 0o644, false},
	} {
		if got := requestIsRoots(c.uid, c.mode); got != c.ok {
			t.Errorf("%s: root's alone %v, want %v", label, got, c.ok)
		}
	}

	for raw, ok := range map[string]bool{
		`{"checkout":"/work/a/b","name":"x"}`:             true,
		`{"checkout":"/work/a/b","name":"x"}{"name":"y"}`: false,
		`{"checkout":"/work/a/b","name":"x","token":"t"}`: false,
		`[]`: false,
	} {
		if _, err := parseAgentRequest([]byte(raw)); (err == nil) != ok {
			t.Errorf("%s parsed %v, want %v", raw, err == nil, ok)
		}
	}
}

func installedAgent(t *testing.T) string {
	t.Helper()

	claude := filepath.Join(t.TempDir(), "claude")
	if err := forkSafeWriteFile(claude, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	return claude
}

// A START IS REFUSED UNLESS IT IS ONE: a checkout, a name and a conversation the plane
// would have sent, and an agent installed.
func TestAnAgentStartIsCheckedBeforeAnythingRuns(t *testing.T) {
	t.Parallel()

	good := agentStartConfig{checkout: t.TempDir(), name: "feature-x", claude: installedAgent(t)}
	if err := good.check(); err != nil {
		t.Fatalf("a whole start was refused: %v", err)
	}

	for name, tc := range map[string]struct {
		mutate func(*agentStartConfig)
		want   string
	}{
		"a relative checkout":   {func(c *agentStartConfig) { c.checkout = "work/x" }, "absolute, clean"},
		"a climbing checkout":   {func(c *agentStartConfig) { c.checkout += "/../x" }, "absolute, clean"},
		"a missing checkout":    {func(c *agentStartConfig) { c.checkout += "-gone" }, "not a directory"},
		"an upper-case name":    {func(c *agentStartConfig) { c.name = "Feature" }, "--name"},
		"a name with a space":   {func(c *agentStartConfig) { c.name = "a b" }, "--name"},
		"no name":               {func(c *agentStartConfig) { c.name = "" }, "--name"},
		"a conversation":        {func(c *agentStartConfig) { c.conversation = "last" }, "--conversation"},
		"an upper conversation": {func(c *agentStartConfig) { c.conversation = "550E8400-E29B-41D4-A716-446655440000" }, "--conversation"},
		"no agent":              {func(c *agentStartConfig) { c.claude += "-gone" }, "accepts no claude-code"},
	} {
		c := good
		tc.mutate(&c)

		if err := c.check(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want it to say %q", name, err, tc.want)
		}
	}
}

// THE AGENT STARTS IN REMOTE CONTROL UNDER THE WORKSPACE'S NAME, ON THE CONVERSATION IT
// WAS ASKED FOR OR A NEW ONE, AND NEVER ON WHICHEVER RAN LAST.
func TestTheAgentStartsOnAnExplicitConversation(t *testing.T) {
	t.Parallel()

	c := agentStartConfig{claude: "/usr/local/bin/claude", name: "feature-x"}
	if got := c.argv(); !slices.Equal(got, []string{"/usr/local/bin/claude", "--remote-control", "feature-x"}) {
		t.Errorf("a new conversation's argv = %q", got)
	}

	// A NEW CONVERSATION UNDER THE ID BILLET CHOSE (#1037), which it can resume elsewhere.
	c.conversation = "550e8400-e29b-41d4-a716-446655440000"
	if got := c.argv(); !slices.Equal(got, []string{"/usr/local/bin/claude", "--remote-control", "feature-x",
		"--session-id", c.conversation}) {
		t.Errorf("a new conversation under billet's id has argv %q", got)
	}

	c.resume = true
	if got := c.argv(); !slices.Equal(got, []string{"/usr/local/bin/claude", "--remote-control", "feature-x",
		"--resume", c.conversation}) {
		t.Errorf("a resumed conversation's argv = %q", got)
	}

	for _, arg := range c.argv() {
		if arg == "--continue" || arg == "-c" {
			t.Errorf("the agent was started with %s", arg)
		}
	}

	// A RESUME NAMING NO CONVERSATION IS NO START.
	if err := (agentStartConfig{checkout: "/work/a/b", name: "x", resume: true}).check(); err == nil ||
		!strings.Contains(err.Error(), "none is named") {
		t.Errorf("a resume naming no conversation was checked as %v", err)
	}

	if req, err := parseAgentRequest([]byte(`{"checkout":"/work/a/b","name":"x","conversation":"` + c.conversation +
		`","resume":true}`)); err != nil || !req.Resume {
		t.Errorf("a resume's request parsed as %+v, %v", req, err)
	}
}

// THE AGENT'S ENVIRONMENT IS BUILT FROM NOTHING: its configuration in the home only when
// one is mounted, updates off, and what billet sets after the owner's secrets so it wins.
func TestTheAgentsEnvironmentIsBilletsOwn(t *testing.T) {
	t.Setenv("BILLET_LEAK_CHECK", "from-the-starters-environment")

	account := agentUser{name: "runner", home: "/home/runner", uid: 1001, gid: 1001}

	without, err := agentEnvironment(agentStartConfig{}, account)
	if err != nil {
		t.Fatal(err)
	}

	with, err := agentEnvironment(agentStartConfig{home: true}, account)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"HOME=/home/runner", "USER=runner", "DISABLE_AUTOUPDATER=1", agentPath} {
		if !slices.Contains(without, want) || !slices.Contains(with, want) {
			t.Errorf("the environment lacks %s: %q", want, with)
		}
	}

	// CLAUDE'S IN THE SHARED HOME, CODEX'S ON THE VM'S OWN DISK (the layout ruled on
	// 2026-12-02): its auth.json and config.toml are links the prelude makes.
	homeVars := []string{"CLAUDE_CONFIG_DIR=/var/lib/billet/home/claude", "CODEX_HOME=/home/runner/.codex"}
	for _, v := range homeVars {
		if !slices.Contains(with, v) {
			t.Errorf("a start with a home lacks %s: %q", v, with)
		}

		if slices.Contains(without, v) {
			t.Errorf("a start with no home names %s, a directory nothing mounted", v)
		}
	}

	for _, kv := range with {
		if strings.Contains(kv, "BILLET_LEAK_CHECK") {
			t.Errorf("the starter's own environment reached the agent: %s", kv)
		}
	}
}

// THE PRELUDE LAYS OUT CODEX'S HOME AS RULED: a local directory, made if it is not there,
// whose auth.json and config.toml are links into the shared home's codex/, a link that
// pointed elsewhere replaced, and a file or directory the account made there kept; nothing
// at all without a home; then it runs the agent's tmux at umask 077.
func TestThePreludeLaysOutCodexsHomeAsRuled(t *testing.T) {
	t.Parallel()

	for label, c := range map[string]struct {
		home bool
		// before lays out the local CODEX_HOME before the prelude runs.
		before func(t *testing.T, local string)
		// links are the names that end as links into the shared home; kept are the names
		// that end as what the account made.
		links, kept []string
	}{
		"a fresh home": {home: true, links: []string{"auth.json", "config.toml"}},
		"a stale link": {home: true, links: []string{"auth.json", "config.toml"},
			before: func(t *testing.T, local string) {
				t.Helper()
				mustMkdir(t, local)

				// A LINK TO A FILE THAT IS THERE, so only its being a link says it is replaced.
				elsewhere := filepath.Join(filepath.Dir(local), "elsewhere.json")
				if err := os.WriteFile(elsewhere, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}

				if err := os.Symlink(elsewhere, filepath.Join(local, "auth.json")); err != nil {
					t.Fatal(err)
				}
			}},
		"a login made here": {home: true, links: []string{"config.toml"}, kept: []string{"auth.json"},
			before: func(t *testing.T, local string) {
				t.Helper()
				mustMkdir(t, local)

				if err := os.WriteFile(filepath.Join(local, "auth.json"), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}},
		"a directory named auth.json": {home: true, links: []string{"config.toml"}, kept: []string{"auth.json"},
			before: func(t *testing.T, local string) {
				t.Helper()
				mustMkdir(t, filepath.Join(local, "auth.json"))
			}},
		"no home": {},
	} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			shared, local := filepath.Join(dir, "home", "codex"), filepath.Join(dir, "runner", ".codex")
			ran := filepath.Join(dir, "ran")

			if c.before != nil {
				c.before(t, local)
			}

			arg := ""
			if c.home {
				arg = shared
			}

			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", agentPrelude, "billet-agent", arg, local,
				"/bin/sh", "-c", `umask >"$1"`, "agent", ran)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the prelude failed: %v: %s", err, out)
			}

			umask, err := os.ReadFile(ran)
			if err != nil || strings.TrimSpace(string(umask)) != "0077" {
				t.Errorf("the agent ran with umask %q (%v), want 0077", umask, err)
			}

			entries, err := os.ReadDir(local)
			if !c.home {
				if err == nil {
					t.Errorf("a start with no home made Codex's home: %v", entries)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			var links, kept []string

			for _, e := range entries {
				target, err := os.Readlink(filepath.Join(local, e.Name()))
				if err != nil {
					// KEPT WHOLE: the account's login as it wrote it, or its directory.
					if raw, err := os.ReadFile(filepath.Join(local, e.Name())); !e.IsDir() && (err != nil || string(raw) != "{}") {
						t.Errorf("%s was kept as %q (%v), want the account's own bytes", e.Name(), raw, err)
					}

					kept = append(kept, e.Name())

					continue
				}

				if target != filepath.Join(shared, e.Name()) {
					t.Errorf("%s links to %q, want the shared %s", e.Name(), target, e.Name())
				}

				links = append(links, e.Name())
			}

			if !slices.Equal(links, c.links) || !slices.Equal(kept, c.kept) {
				t.Errorf("Codex's local home holds links %v and its own %v, want links %v and its own %v", links, kept,
					c.links, c.kept)
			}

			if nested, err := os.Lstat(filepath.Join(local, "auth.json", "auth.json")); err == nil {
				t.Errorf("a link was made inside a directory named auth.json: %v", nested.Name())
			}
		})
	}
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}

// A SCATTERED PID IS DRAWN WITHIN ITS BOUNDS WHERE THE KERNEL HAS ns_last_pid, and written
// to the kernel's own file; a pid_max too small, or none, is said.
func TestTheAgentsStartScattersItsPIDWithinBounds(t *testing.T) {
	const pidMax = 4194304

	draw := func(t *testing.T, source io.Reader) int {
		t.Helper()

		dir := t.TempDir()
		for name, value := range map[string]string{"pid_max": "4194304\n", "ns_last_pid": "1\n"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		scatterSource = source
		how, err := scatterPID(t.Context(), dir)
		scatterSource = rand.Reader

		if err != nil || how != "ns_last_pid" {
			t.Fatalf("scatter answered %q, %v", how, err)
		}

		raw, err := os.ReadFile(filepath.Join(dir, "ns_last_pid"))
		if err != nil {
			t.Fatal(err)
		}

		pid, err := strconv.Atoi(string(raw))
		if err != nil {
			t.Fatalf("ns_last_pid is %q", raw)
		}

		return pid
	}

	if got := draw(t, bytes.NewReader(make([]byte, 64))); got != scatterLow {
		t.Errorf("the lowest draw set %d, want %d", got, scatterLow)
	}

	if got := draw(t, bytes.NewReader(bytes.Repeat([]byte{0xff, 0x00}, 64))); got < scatterLow ||
		got >= pidMax-scatterHeadroom {
		t.Errorf("a high draw set %d, outside [%d, %d)", got, scatterLow, pidMax-scatterHeadroom)
	}

	if a, b := draw(t, bytes.NewReader([]byte{0, 0, 1, 0})), draw(t, bytes.NewReader([]byte{0, 0, 2, 0})); a == b {
		t.Errorf("two different draws set the same pid %d", a)
	}

	for _, pidMaxText := range []string{"", "1000"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "ns_last_pid"), []byte("1\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if pidMaxText != "" {
			if err := os.WriteFile(filepath.Join(dir, "pid_max"), []byte(pidMaxText), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		if _, err := scatterPID(t.Context(), dir); err == nil {
			t.Errorf("a pid_max of %q was scattered in", pidMaxText)
		}
	}
}

// WHERE THE KERNEL HAS NO ns_last_pid (every guest kernel billet ships, 2026-12-02), THE
// START FORKS A DRAWN COUNT OF THROWAWAY PROCESSES: the next pid moves by at least that
// many, two starts drawing different counts end at different pids, none is made in place
// of the kernel's file, and the most it forks takes bounded time.
func TestAKernelWithoutNsLastPIDIsScatteredByForks(t *testing.T) {
	next := func(t *testing.T) int {
		t.Helper()

		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 0")
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}

		return cmd.Process.Pid
	}

	scatter := func(t *testing.T, count uint16) (int, int, time.Duration) {
		t.Helper()

		dir := t.TempDir()
		before := next(t)

		scatterSource = bytes.NewReader([]byte{byte(count >> 8), byte(count)})
		began := time.Now()
		how, err := scatterPID(t.Context(), dir)
		took := time.Since(began)
		scatterSource = rand.Reader

		if err != nil || !strings.Contains(how, "throwaway processes") {
			t.Fatalf("a kernel without ns_last_pid was scattered by %q, %v", how, err)
		}

		if _, err := os.Stat(filepath.Join(dir, "ns_last_pid")); err == nil {
			t.Error("a scatter made an ns_last_pid the kernel does not have")
		}

		return before, next(t), took
	}

	// THE NEXT PID MOVES BY AT LEAST THE COUNT DRAWN (other processes can only move it
	// further; a pid space that wrapped meanwhile proves nothing either way).
	moved := func(count uint16) int {
		before, after, _ := scatter(t, count)
		if after < before {
			t.Skipf("the pid space wrapped between %d and %d", before, after)
		}

		return after - before
	}

	if got := moved(600); got < 600 {
		t.Errorf("the next pid moved %d after 600 throwaway processes, want at least 600", got)
	}

	// TWO STARTS DRAWING DIFFERENT COUNTS MOVE BY DIFFERENT AMOUNTS: the drawn count, not a
	// constant, is what is forked.
	if small, large := moved(100), moved(1000); large-small < 800 {
		t.Errorf("drawing 100 moved the next pid %d and drawing 1000 moved it %d", small, large)
	}

	// THE MOST IT FORKS, BOUNDED: a failure guard on time, never a condition.
	if _, _, took := scatter(t, scatterForks-1); took > 30*time.Second {
		t.Errorf("forking %d throwaway processes took %v", scatterForks-1, took)
	}
}

// THE START SCATTERS ITS PID BEFORE IT STARTS THE AGENT: the call is in agentStart, ahead of
// the command that runs the runner's prelude and tmux.
func TestTheAgentsStartScattersItsPIDFirst(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("agent.go")
	if err != nil {
		t.Fatal(err)
	}

	_, body, found := strings.Cut(string(raw), "\nfunc startAdmitted(")
	if !found {
		t.Fatal("agent.go has no startAdmitted")
	}

	body, _, _ = strings.Cut(body, "\n}\n")

	scatter, start := strings.Index(body, "scatterPID(scatterCtx, procSysKernel)"),
		strings.Index(body, "startAgentSession(ctx, c, account, environment, attempt)")
	if scatter < 0 || start < 0 || scatter > start {
		t.Errorf("agentStart does not scatter its pid before it starts the agent (at %d, start at %d)", scatter, start)
	}
}

// A SECRET NEVER SAYS WHERE THE AGENT'S CONFIGURATION IS, nor anything else the start
// sets: an owner's ANTHROPIC_API_KEY reaches the agent, a CLAUDE_CONFIG_DIR does not.
func TestASecretNeverSetsTheAgentsOwnNames(t *testing.T) {
	t.Parallel()

	got := secretsForAgent([]string{"ANTHROPIC_API_KEY=sk-test", "CLAUDE_CONFIG_DIR=/tmp/elsewhere",
		"CODEX_HOME=/tmp/elsewhere", "HOME=/root", "DISABLE_AUTOUPDATER=0", "NPM_TOKEN=npm-test"})

	if want := []string{"ANTHROPIC_API_KEY=sk-test", "NPM_TOKEN=npm-test"}; !slices.Equal(got, want) {
		t.Errorf("the agent is given %q of the secrets, want %q", got, want)
	}
}

// A REPORT RECORDS THE STATE AND THE HOOK'S SHORT MESSAGE, BOUNDED, AND NEVER FAILS THE
// HOOK, whatever it was handed.
func TestAReportRecordsTheGuestsWordAndNeverFails(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	long := strings.Repeat("é", maxAgentMessage)
	attempt := strings.Repeat("ab", 16)

	// THE ATTEMPT ITS START GAVE THE AGENT'S ENVIRONMENT, and the conversation it named.
	started := func(k string) string {
		return map[string]string{envAgentAttempt: attempt, envAgentConversation: conversation}[k]
	}

	// A HOOK PAST THE 64 KIB AN EARLIER BOUND TOOK, as a prompt's carries the whole prompt:
	// recorded all the same.
	env, _, _ := testEnv()
	env.Getenv = started
	env.Stdin = strings.NewReader(`{"hook_event_name":"Notification","prompt":"` + strings.Repeat("p", 100<<10) +
		`","message":"needs you\n` + long + `","session_id":"` + conversation + `"}`)

	if err := Run(t.Context(), env, []string{"agent", "report", "waiting", "--state", dir}); err != nil {
		t.Fatalf("report: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, recordName(attempt)))
	if err != nil {
		t.Fatal(err)
	}

	var got agentState
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("the record is not JSON: %s", raw)
	}

	if got.State != "waiting" || got.Event != "Notification" || !strings.HasPrefix(got.Message, "needs you") ||
		len(got.Message) > maxAgentMessage || strings.ContainsRune(got.Message, '\n') || time.Since(got.At) > time.Minute {
		t.Errorf("recorded %+v", got)
	}

	// WHATEVER GOES WRONG IS SAID AND NEVER FAILS THE HOOK: a state outside the three, a write
	// to a directory that is not there (by the agent's own hook, so it reaches the write), and
	// a flag it does not take.
	for _, c := range []struct {
		args []string
		says string
	}{
		{[]string{"agent", "report", "asleep", "--state", dir}, "the state is working, waiting or finished"},
		{[]string{"agent", "report", "working", "--state", filepath.Join(dir, "missing", "deeper")}, "missing"},
		{[]string{"agent", "report", "finished", "--bogus"}, "bogus"},
	} {
		env, _, stderr := testEnv()
		env.Getenv = started
		env.Stdin = strings.NewReader(`{"hook_event_name":"Stop","session_id":"` + conversation + `"}`)

		if err := Run(t.Context(), env, c.args); err != nil {
			t.Errorf("%v failed the hook: %v", c.args, err)
		}

		if !strings.Contains(stderr.String(), c.says) {
			t.Errorf("%v said %q, not what went wrong (%q)", c.args, stderr.String(), c.says)
		}
	}
}

// THE AGENT'S DIRECTORIES ARE THE HOME'S OWN NAMES, which the start's environment and the
// receiver's mount share.
func TestTheHomesDirectoriesAreOneSpelling(t *testing.T) {
	t.Parallel()

	if agentauth.HomeMount != "/var/lib/billet/home" || agentauth.HomeClaudeDir != "claude" ||
		agentauth.HomeCodexDir != "codex" {
		t.Errorf("the home's spelling moved: %s %s %s; the image's profile and managed settings name these",
			agentauth.HomeMount, agentauth.HomeClaudeDir, agentauth.HomeCodexDir)
	}
}

// A BEGUN CONVERSATION THAT ENDS AT ONCE IS RESUMED, ONCE, AND A RESUME THAT ENDS IS SAID:
// never turned into a new conversation under the id its owner asked to go on with, and a
// start with no conversation named is asked once.
func TestAnAgentThatEndsIsResumedOnlyFromABegin(t *testing.T) {
	t.Parallel()

	const id = "0f6c2b8e-3a4d-4c1e-9b7a-2d5e8f1a6c3b"

	refused := &agentExit{Code: 1}

	for name, c := range map[string]struct {
		conversation      string
		resume, beganHere bool
		// up answers each watch in turn, and ends is how each attempt that ended recorded its end,
		// Claude Code's refusal (status 1) where none is given; nil is no record.
		up      []bool
		ends    []*agentExit
		asked   []bool
		wantErr bool
		// handed is a start that answers done on a crash its command recorded, for the supervisor
		// to start again (#1463).
		handed bool
	}{
		// #1391: A SUPERVISOR'S RESUME OF A CONVERSATION THIS GUEST BEGAN that ends at once with
		// Claude Code's refusal is one it never kept, begun once under its id; never one its owner
		// asked to resume, never one that ended otherwise, and never after an end its owner chose.
		"a restart's resume that ends, begun here": {conversation: id, resume: true, beganHere: true,
			up: []bool{false, true}, asked: []bool{true, false}},
		"a restart's resume that ends twice": {conversation: id, resume: true, beganHere: true,
			up: []bool{false, false}, asked: []bool{true, false}, wantErr: true},
		// #1463: A CRASH BY A SIGNAL AS THE START ENDS IS THE SUPERVISOR'S, its unit left active; an
		// exit status of the agent's own is said, as it ends the agent every time.
		"a begin that crashed by a signal": {conversation: id, up: []bool{false},
			ends: []*agentExit{{Signal: 11}}, asked: []bool{false}, handed: true},
		"a restart's resume that stays up": {conversation: id, resume: true, beganHere: true, up: []bool{true},
			asked: []bool{true}},
		"a restart's resume its owner exited": {conversation: id, resume: true, beganHere: true, up: []bool{false},
			ends: []*agentExit{{}}, asked: []bool{true}, wantErr: true},
		"a restart's resume that crashed otherwise": {conversation: id, resume: true, beganHere: true,
			up: []bool{false}, ends: []*agentExit{{Signal: 11}}, asked: []bool{true}, handed: true},
		"a restart's resume that recorded nothing": {conversation: id, resume: true, beganHere: true,
			up: []bool{false}, ends: []*agentExit{nil}, asked: []bool{true}, wantErr: true},
		"a begin its owner exited at once": {conversation: id, up: []bool{false}, ends: []*agentExit{{}},
			asked: []bool{false}, wantErr: true},
		"a begin that was stopped": {conversation: id, up: []bool{false}, ends: []*agentExit{{Code: 143, Stopped: true}},
			asked: []bool{false}, wantErr: true},
		// AN END NOT RECORDED YET may be a stop its command still waits on: no fallback over it.
		"a begin that ended recording nothing": {conversation: id, up: []bool{false},
			ends: []*agentExit{nil}, asked: []bool{false}, wantErr: true},
		"a begin that stays up":      {conversation: id, up: []bool{true}, asked: []bool{false}},
		"a begin that ends, resumed": {conversation: id, up: []bool{false, true}, asked: []bool{false, true}},
		"a begin that ends twice":    {conversation: id, up: []bool{false, false}, asked: []bool{false, true}, wantErr: true},
		"a resume that ends":         {conversation: id, resume: true, up: []bool{false}, asked: []bool{true}, wantErr: true},
		// NEVER A FALLBACK OVER A CRASH BY A SIGNAL, whose resume could replace its evidence with a
		// refusal and leave nothing for the supervisor to restart.
		"a begin that crashed by a signal, not resumed": {conversation: id, up: []bool{false, false},
			ends: []*agentExit{{Signal: 11}, {Code: 1}}, asked: []bool{false}, handed: true},
		"a begin that exited 2, not resumed": {conversation: id, up: []bool{false, false},
			ends: []*agentExit{{Code: 2}}, asked: []bool{false}, wantErr: true},
		"no conversation that ends": {up: []bool{false}, asked: []bool{false}, wantErr: true},
		"a resume that stays up":    {conversation: id, resume: true, up: []bool{true}, asked: []bool{true}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				asked []bool
				said  strings.Builder
			)

			watches := 0

			want := agentStartConfig{checkout: "/work/acme/web", name: "feature-x", conversation: c.conversation,
				resume: c.resume, beganHere: c.beganHere, permissionMode: "acceptEdits"}

			err := startAndWatch(want,
				func(cfg agentStartConfig) (agentStartConfig, string, error) {
					asked = append(asked, cfg.resume)

					// THE SAME START, ITS MODE ALONE CHANGED: never another conversation, and its
					// permission mode on every attempt.
					if got := cfg; got.checkout != want.checkout || got.name != want.name ||
						got.conversation != want.conversation || got.permissionMode != want.permissionMode {
						t.Errorf("the agent was asked %+v, want %+v but for its mode", got, want)
					}

					// A BEGIN FROM A RESTART'S RESUME IS NEVER ASKED ITS PROMPT, nor a resume again.
					if !cfg.resume && cfg.beganHere {
						t.Errorf("a begin still says it is a resume of a conversation begun here: %+v", cfg)
					}

					return cfg, strconv.Itoa(len(asked) - 1), nil
				}, func(agentStartConfig) (bool, error) {
					up := c.up[watches]
					watches++

					return up, nil
				}, func(attempt string) (agentExit, error) {
					i, err := strconv.Atoi(attempt)
					if err != nil || i >= len(c.up) {
						t.Fatalf("the end of attempt %q was asked, which was never started", attempt)
					}

					switch {
					case i >= len(c.ends):
						return *refused, nil
					case c.ends[i] == nil:
						return agentExit{}, os.ErrNotExist
					}

					return *c.ends[i], nil
				}, &said)

			if (err != nil) != c.wantErr {
				t.Errorf("the start answered %v, want an error %v", err, c.wantErr)
			}

			if got := strings.Contains(said.String(), "its supervisor starts it again"); got != c.handed {
				t.Errorf("the start handed its crash to the supervisor %t, want %t; it said %q", got, c.handed,
					said.String())
			}

			if !slices.Equal(asked, c.asked) {
				t.Errorf("the agent was asked to resume %v, want %v", asked, c.asked)
			}
		})
	}
}

// A START OR A WATCH THAT FAILS IS THE START'S ANSWER, never followed by another start.
func TestAnAgentStartsFailureIsItsAnswer(t *testing.T) {
	t.Parallel()

	const id = "0f6c2b8e-3a4d-4c1e-9b7a-2d5e8f1a6c3b"

	failed := errors.New("tmux could not be asked")

	for name, c := range map[string]struct {
		startErr, watchErr error
		starts             int
	}{
		"a start that fails": {startErr: failed, starts: 1},
		"a watch that fails": {watchErr: failed, starts: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			starts := 0

			err := startAndWatch(agentStartConfig{conversation: id}, func(cfg agentStartConfig) (agentStartConfig,
				string, error,
			) {
				starts++

				return cfg, "", c.startErr
			}, func(agentStartConfig) (bool, error) {
				return false, c.watchErr
			}, func(string) (agentExit, error) {
				return agentExit{Code: 1}, nil
			}, io.Discard)

			if !errors.Is(err, failed) || starts != c.starts {
				t.Errorf("the start answered %v after %d starts, want %v after %d", err, starts, failed, c.starts)
			}
		})
	}
}

// A SCHEDULED RUN'S FALLBACKS GO ON WITH ITS TASK, OR ASK IT ITS FIRST TIME (#1464): a begin
// refused, its conversation kept already (a guest's reboot), is resumed with billet's continuation,
// an owner's never; a restart's resume of a conversation Claude Code never kept, which was never
// asked its prompt, begins it with the run's prompt, an owner's without; and each attempt a
// fallback begins says it replaced the one before.
func TestAScheduledRunsFallbacksGoOnWithItsTask(t *testing.T) {
	t.Parallel()

	const id = "0f6c2b8e-3a4d-4c1e-9b7a-2d5e8f1a6c3b"

	task := "Fix the flaky test."

	for name, c := range map[string]struct {
		start agentStartConfig
		// finds is a finish the first attempt's begin found, and asked a record it found of the agent
		// it replaced; continued, resume and prompt are the second attempt's start.
		finds, asked      bool
		continued, resume bool
		prompt            string
	}{
		// A FINISH THE FIRST BEGIN FOUND HOLDS FOR EVERY FALLBACK AFTER IT.
		"a scheduled run's begin refused, its first begin finding a finish": {start: agentStartConfig{
			conversation: id, task: task, prompt: task}, finds: true, resume: true},
		"a scheduled run's resume never kept, its first begin finding a finish": {start: agentStartConfig{
			conversation: id, task: task, resume: true, beganHere: true, continued: true}, finds: true},
		// AN AGENT A HOOK RECORDED WAS ASKED ITS PROMPT, and its resume is never begun again with it.
		"a scheduled run's resume never kept, its replaced agent having recorded": {start: agentStartConfig{
			conversation: id, task: task, resume: true, beganHere: true, continued: true}, asked: true},
		"a scheduled run's begin refused": {start: agentStartConfig{conversation: id, task: task, prompt: task},
			resume: true, continued: true},
		// A PERSON'S WORKSPACE HAS NO RUN'S PROMPT TO WITHHOLD, and is never told of one.
		"a person's resume never kept": {start: agentStartConfig{conversation: id, resume: true, beganHere: true}},
		"an owner's begin refused": {start: agentStartConfig{conversation: id, task: task, owner: true},
			resume: true},
		"a person's begin refused": {start: agentStartConfig{conversation: id}, resume: true},
		"a scheduled run's restart's resume never kept": {start: agentStartConfig{conversation: id, task: task,
			resume: true, beganHere: true, continued: true}, prompt: task},
		"an owner's resume never kept": {start: agentStartConfig{conversation: id, task: task, resume: true,
			beganHere: true, owner: true}},
		// A RUN WHOSE FINISH IS LATCHED, OR MAY BE, IS NEITHER TOLD TO GO ON NOR ASKED ITS PROMPT.
		"a finished run's begin refused": {start: agentStartConfig{conversation: id, task: task, prompt: task,
			finishedRun: true}, resume: true},
		"a finished run's restart's resume never kept": {start: agentStartConfig{conversation: id, task: task,
			resume: true, beganHere: true, finishedRun: true}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var asked []agentStartConfig

			up := []bool{false, true}
			watches := 0

			var said strings.Builder

			err := startAndWatch(c.start, func(cfg agentStartConfig) (agentStartConfig, string, error) {
				asked = append(asked, cfg)

				began := cfg
				began.finishedRun = began.finishedRun || c.finds && len(asked) == 1
				began.promptAsked = began.promptAsked || c.asked && len(asked) == 1

				return began, strconv.Itoa(len(asked) - 1), nil
			}, func(agentStartConfig) (bool, error) {
				watches++

				return up[watches-1], nil
			}, func(string) (agentExit, error) {
				return agentExit{Code: 1}, nil
			}, &said)
			if err != nil || len(asked) != 2 {
				t.Fatalf("the start answered %v after %d attempts, want two and done", err, len(asked))
			}

			if first, second := asked[0], asked[1]; first.replaced || !second.replaced ||
				second.resume != c.resume || second.continued != c.continued || second.prompt != c.prompt {
				t.Errorf("the second attempt was asked %+v, want replaced, resume %t, continued %t, prompt %q",
					second, c.resume, c.continued, c.prompt)
			}

			// A SCHEDULED RUN'S PROMPT WITHHELD AS IT IS BEGUN AGAIN IS SAID.
			withheld := c.start.beganHere && c.start.task != "" && !c.start.owner && c.prompt == ""
			if got := strings.Contains(said.String(), "prompt is not asked again"); got != withheld {
				t.Errorf("the start said %q, want the prompt said withheld %t", said.String(), withheld)
			}
		})
	}
}

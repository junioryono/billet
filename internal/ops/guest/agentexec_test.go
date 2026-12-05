package guest

import (
	"context"
	"errors"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A SCHEDULED RUN'S AGENT IS ASKED ITS PROMPT ONCE, WHERE ITS CONVERSATION BEGINS (#1321): the
// begin's command is this binary's exec of Claude Code with the prompt read from its file, a
// resume's carries none, and the mode is on both. EVERY ATTEMPT'S COMMAND IS THE EXEC (#1391),
// which records how the agent ended in the agent's state directory.
func TestAScheduledRunsAgentIsAskedItsPromptOnce(t *testing.T) {
	t.Parallel()

	c := agentStartConfig{claude: "/usr/local/bin/claude", name: "nightly-20261207-0900", conversation: conversation,
		prompt: "Fix the flaky test.", permissionMode: "acceptEdits", promptFile: "/run/billet/agent-prompt",
		billet: "/usr/libexec/billet/billet", state: "/run/billet/agent"}

	claude := []string{"/usr/local/bin/claude", "--remote-control", "nightly-20261207-0900", "--session-id",
		conversation, "--permission-mode", "acceptEdits"}
	exec := []string{"/usr/libexec/billet/billet", "guest", "agent", "exec", "--state", "/run/billet/agent"}

	if got, want := c.command(), append(append(exec, "--prompt", "/run/billet/agent-prompt", "--"), claude...); !slices.Equal(got, want) {
		t.Errorf("the begin's command is %q, want %q", got, want)
	}

	resumed := c
	resumed.resume = true

	if got := resumed.command(); !slices.Equal(got[:len(exec)+1], append(exec, "--")) ||
		slices.Contains(got, "--prompt") || !slices.Contains(got, "--resume") ||
		!slices.Contains(got, "--permission-mode") {
		t.Errorf("the resume's command is %q, want the exec of Claude Code's resume, no prompt, in the run's mode", got)
	}

	// THE SESSION'S COMMAND, AS THE START RUNS IT, IS THE EXEC, ending in Claude Code's, and
	// tmux's arguments never hold the prompt.
	args := sessionArgs(c, agentUser{home: t.TempDir()}, agentAttempt{id: strings.Repeat("ab", 16),
		conversation: conversation})
	if i := slices.Index(args, "exec"); i < 0 || !slices.Equal(args[len(args)-len(claude):], claude) ||
		slices.Contains(args, c.prompt) {
		t.Errorf("the session's arguments are %q, want the exec of Claude Code's command and no prompt", args)
	}

	// A PERSON'S WORKSPACE, asked nothing: the exec of Claude Code, no prompt, no mode.
	plain := agentStartConfig{claude: "/usr/local/bin/claude", name: "w", conversation: conversation,
		billet: "/usr/libexec/billet/billet", state: "/run/billet/agent"}
	if got := plain.command(); !slices.Equal(got[:len(exec)+1], append(exec, "--")) ||
		slices.Contains(got, "--prompt") || slices.Contains(got, "--permission-mode") {
		t.Errorf("an unscheduled agent's command is %q, want the exec of Claude Code's alone", got)
	}
}

// THE PROMPT IS THE AGENT'S LAST ARGUMENT, AFTER "--", whatever it says: one that begins with
// "-" or holds quotes and newlines reaches Claude Code whole, never as a flag.
func TestThePromptIsTheAgentsLastArgument(t *testing.T) {
	t.Parallel()

	prompt := "--dangerously-skip-permissions \"$(rm -rf /)\"\n\tand a second line"
	path := filepath.Join(t.TempDir(), "agent-prompt")

	if err := os.WriteFile(path, []byte(prompt), 0o644); err != nil {
		t.Fatal(err)
	}

	var got []string

	env, _, _ := testEnv()

	err := agentExec(t.Context(), env, []string{"--prompt", path, "--state", t.TempDir(), "--", "/usr/local/bin/claude",
		"--remote-control", "w"},
		func(_ context.Context, argv, _ []string, _ <-chan os.Signal) (agentExit, error) {
			got = argv

			return agentExit{}, nil
		}, func(iofs.FileInfo) bool { return true })
	if err != nil {
		t.Fatalf("agentExec: %v", err)
	}

	if want := []string{"/usr/local/bin/claude", "--remote-control", "w", "--", prompt}; !slices.Equal(got, want) {
		t.Errorf("the agent became %q, want %q", got, want)
	}
}

// A PROMPT THAT IS NOT ONE ITS START LEFT STARTS NOTHING: a file not root's alone, a link, an
// empty one, one past its bound, or one with a NUL; and its words are never quoted.
func TestAPromptItsStartDidNotLeaveStartsNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	write := func(name, body string) string {
		t.Helper()

		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}

		return p
	}

	good := write("good", "secret words of the owner")

	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		path  string
		roots bool
	}{
		"not root's":     {good, false},
		"a link":         {link, true},
		"empty":          {write("empty", ""), true},
		"past its bound": {write("long", strings.Repeat("a", maxAgentPrompt+1)), true},
		"a NUL":          {write("nul", "a\x00b"), true},
		"absent":         {filepath.Join(dir, "none"), true},
	} {
		started := false
		env, _, _ := testEnv()

		err := agentExec(t.Context(), env, []string{"--prompt", c.path, "--", "/usr/local/bin/claude"},
			func(context.Context, []string, []string, <-chan os.Signal) (agentExit, error) {
				started = true

				return agentExit{}, errors.New("must not start")
			}, func(iofs.FileInfo) bool { return c.roots })
		if err == nil || started || strings.Contains(err.Error(), "secret words") {
			t.Errorf("%s: started %t, answered %v; want refused before starting, quoting nothing", name, started, err)
		}
	}
}

// A START'S TASK IS ONE A SCHEDULED RUN MAY GIVE: a prompt only where its conversation begins,
// a mode of the set only beside a prompt, and a prompt within its bound.
func TestAStartsTaskIsOneAScheduledRunMayGive(t *testing.T) {
	t.Parallel()

	base := func() agentStartConfig {
		return agentStartConfig{checkout: t.TempDir(), name: "w", conversation: conversation, prompt: "do it",
			permissionMode: "bypassPermissions", claude: "/nonexistent"}
	}

	for name, change := range map[string]func(c *agentStartConfig){
		"a resumed conversation":  func(c *agentStartConfig) { c.resume = true },
		"no conversation":         func(c *agentStartConfig) { c.conversation = "" },
		"a mode with no prompt":   func(c *agentStartConfig) { c.prompt = "" },
		"begun here, not resumed": func(c *agentStartConfig) { c.beganHere = true },
		"a mode outside the set":  func(c *agentStartConfig) { c.permissionMode = "plan" },
		"a NUL":                   func(c *agentStartConfig) { c.prompt = "a\x00b" },
		"past its bound":          func(c *agentStartConfig) { c.prompt = strings.Repeat("a", maxAgentPrompt+1) },
	} {
		c := base()
		change(&c)

		if err := c.check(); err == nil || strings.Contains(err.Error(), "not installed") {
			t.Errorf("%s: check answered %v, want the task refused before the agent's install is asked", name, err)
		}
	}

	// THE TASK ITSELF IS NOT WHAT REFUSES A GOOD ONE: only the missing agent does. A
	// supervisor's restart of a scheduled run is a resume in its mode, never its prompt again
	// (#1391).
	restart := base()
	restart.prompt, restart.resume, restart.beganHere = "", true, true

	for name, c := range map[string]agentStartConfig{"a begin": base(), "a restart's resume": restart} {
		if err := c.check(); err == nil || !strings.Contains(err.Error(), "not installed") {
			t.Errorf("%s: a good task's check answered %v, want only the agent's absence", name, err)
		}
	}
}

// A SCHEDULED RUN'S AGENT STARTED AGAIN IS TOLD TO GO ON, IN BILLET'S WORDS (#1464): a resume that
// restarts it carries the exec's --continuation, which reaches Claude Code as its last argument
// after "--"; a begin carries its prompt instead, a resume that is no restart of a scheduled run
// carries neither, and the exec refuses both at once.
func TestAScheduledRunsRestartGoesOnWithItsTask(t *testing.T) {
	t.Parallel()

	c := agentStartConfig{claude: "/usr/local/bin/claude", name: "nightly", conversation: conversation,
		task: "Fix the flaky test.", permissionMode: "acceptEdits", promptFile: "/run/billet/agent-prompt",
		billet: "/usr/libexec/billet/billet", state: "/run/billet/agent", resume: true, continued: true}

	got := c.command()
	if i, j := slices.Index(got, "--continuation"), slices.Index(got, "--"); i < 0 || j < i ||
		slices.Contains(got, "--prompt") || !slices.Contains(got, "--resume") {
		t.Errorf("a scheduled run's restart's command is %q, want the exec's --continuation before its command", got)
	}

	for name, other := range map[string]agentStartConfig{
		"a resume that is no restart": {claude: c.claude, name: c.name, conversation: conversation, task: c.task,
			billet: c.billet, state: c.state, resume: true},
		"a begin": {claude: c.claude, name: c.name, conversation: conversation, task: c.task, prompt: c.task,
			promptFile: c.promptFile, billet: c.billet, state: c.state, continued: true},
		"a begin with nothing to ask": {claude: c.claude, name: c.name, conversation: conversation, task: c.task,
			billet: c.billet, state: c.state, continued: true},
	} {
		if slices.Contains(other.command(), "--continuation") {
			t.Errorf("%s's command is %q, want no continuation", name, other.command())
		}
	}

	var argv []string

	env, _, _ := testEnv()

	err := agentExec(t.Context(), env, []string{"--continuation", "--state", t.TempDir(), "--",
		"/usr/local/bin/claude", "--resume", conversation},
		func(_ context.Context, got, _ []string, _ <-chan os.Signal) (agentExit, error) {
			argv = got

			return agentExit{}, nil
		}, func(iofs.FileInfo) bool { return true })
	if err != nil {
		t.Fatalf("agentExec: %v", err)
	}

	if want := []string{"/usr/local/bin/claude", "--resume", conversation, "--",
		"Continue the task you were given; the session was restarted."}; !slices.Equal(argv, want) {
		t.Errorf("the agent became %q, want %q", argv, want)
	}

	path := filepath.Join(t.TempDir(), "agent-prompt")
	if err := os.WriteFile(path, []byte("Fix the flaky test."), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := agentExec(t.Context(), env, []string{"--continuation", "--prompt", path, "--state", t.TempDir(), "--",
		"/usr/local/bin/claude"}, func(context.Context, []string, []string, <-chan os.Signal) (agentExit, error) {
		t.Error("an agent was run with a prompt and a continuation both")

		return agentExit{}, nil
	}, func(iofs.FileInfo) bool { return true }); err == nil || !strings.Contains(err.Error(), "never both given") {
		t.Errorf("a prompt and a continuation both answered %v, want them refused as never both given", err)
	}
}

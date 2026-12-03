package guest

import (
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
// resume's is Claude Code's alone, and the mode is on both.
func TestAScheduledRunsAgentIsAskedItsPromptOnce(t *testing.T) {
	t.Parallel()

	c := agentStartConfig{claude: "/usr/local/bin/claude", name: "nightly-20261207-0900", conversation: conversation,
		prompt: "Fix the flaky test.", permissionMode: "acceptEdits", promptFile: "/run/billet/agent-prompt",
		billet: "/usr/libexec/billet/billet"}

	claude := []string{"/usr/local/bin/claude", "--remote-control", "nightly-20261207-0900", "--session-id",
		conversation, "--permission-mode", "acceptEdits"}

	if got, want := c.command(), append([]string{"/usr/libexec/billet/billet", "guest", "agent", "exec", "--prompt",
		"/run/billet/agent-prompt", "--"}, claude...); !slices.Equal(got, want) {
		t.Errorf("the begin's command is %q, want %q", got, want)
	}

	resumed := c
	resumed.resume = true

	if got := resumed.command(); slices.Contains(got, "exec") || !slices.Contains(got, "--resume") ||
		!slices.Contains(got, "--permission-mode") {
		t.Errorf("the resume's command is %q, want Claude Code's resume alone, in the run's mode", got)
	}

	// THE SESSION'S COMMAND, AS THE START RUNS IT, IS THE EXEC, ending in Claude Code's, and
	// tmux's arguments never hold the prompt.
	args := sessionArgs(c, agentUser{home: t.TempDir()}, agentAttempt{id: strings.Repeat("ab", 16),
		conversation: conversation})
	if i := slices.Index(args, "exec"); i < 0 || !slices.Equal(args[len(args)-len(claude):], claude) ||
		slices.Contains(args, c.prompt) {
		t.Errorf("the session's arguments are %q, want the exec of Claude Code's command and no prompt", args)
	}

	// A PERSON'S WORKSPACE, asked nothing: Claude Code alone, no mode.
	plain := agentStartConfig{claude: "/usr/local/bin/claude", name: "w", conversation: conversation}
	if got := plain.command(); slices.Contains(got, "exec") || slices.Contains(got, "--permission-mode") {
		t.Errorf("an unscheduled agent's command is %q, want Claude Code's alone", got)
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

	err := agentExec(env, []string{"--prompt", path, "--", "/usr/local/bin/claude", "--remote-control", "w"},
		func(argv0 string, argv, _ []string) error {
			got = append([]string{argv0}, argv...)

			return nil
		}, func(iofs.FileInfo) bool { return true })
	if err != nil {
		t.Fatalf("agentExec: %v", err)
	}

	if want := []string{"/usr/local/bin/claude", "/usr/local/bin/claude", "--remote-control", "w", "--",
		prompt}; !slices.Equal(got, want) {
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

		err := agentExec(env, []string{"--prompt", c.path, "--", "/usr/local/bin/claude"},
			func(string, []string, []string) error {
				started = true

				return errors.New("must not start")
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
		"a resumed conversation": func(c *agentStartConfig) { c.resume = true },
		"no conversation":        func(c *agentStartConfig) { c.conversation = "" },
		"a mode with no prompt":  func(c *agentStartConfig) { c.prompt = "" },
		"a mode outside the set": func(c *agentStartConfig) { c.permissionMode = "plan" },
		"a NUL":                  func(c *agentStartConfig) { c.prompt = "a\x00b" },
		"past its bound":         func(c *agentStartConfig) { c.prompt = strings.Repeat("a", maxAgentPrompt+1) },
	} {
		c := base()
		change(&c)

		if err := c.check(); err == nil || strings.Contains(err.Error(), "not installed") {
			t.Errorf("%s: check answered %v, want the task refused before the agent's install is asked", name, err)
		}
	}

	// THE TASK ITSELF IS NOT WHAT REFUSES A GOOD ONE: only the missing agent does.
	if c := base(); c.check() == nil || !strings.Contains(c.check().Error(), "not installed") {
		t.Errorf("a good task's check answered %v, want only the agent's absence", c.check())
	}
}

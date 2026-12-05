package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/regularfile"
)

// agentContinuation is what a scheduled run's agent started again is told (#1464): billet's
// words, never its owner's. Claude Code takes it as the resumed conversation's next turn
// (2.1.331, measured 2026-12-05: its UserPromptSubmit hook fires and the request ends with it).
const agentContinuation = "Continue the task you were given; the session was restarted."

// agentRun runs the agent's command and answers how it ended (runAgentChild), passing on
// each signal on stop.
type agentRun func(ctx context.Context, argv, envv []string, stop <-chan os.Signal) (agentExit, error)

// agentExec is `billet guest agent exec [--prompt FILE] [--state DIR] -- COMMAND...`: the
// command every attempt of the agent runs in its tmux pane (#1391), as the workspace's
// account, with the environment the pane gave it. It runs COMMAND as its child and waits for
// it, and records how it ended in DIR (the agent's state directory) under the attempt its
// environment names, for the guest's supervisor to judge whether it ended unexpectedly; it
// then exits with the agent's own status. A terminate, a hang-up, an interrupt or a quit sent
// to it is passed on to the agent and recorded as a stop.
//
// Where a scheduled run's conversation begins (#1321), --prompt names the prompt its start
// left, root's, and COMMAND is run with the prompt as its last argument after "--", so no
// shell quotes it and a prompt that begins with "-" is never read as a flag. Where a scheduled
// run's agent is started again (#1464), --continuation runs it with billet's own continuation
// there instead.
func agentExec(ctx context.Context, env cli.Env, args []string, run agentRun, roots func(iofs.FileInfo) bool) error {
	fs := cli.NewFlagSet("billet guest agent exec", env.Stdout)

	path := fs.String("prompt", "", "the prompt its start left, root's; none without it")
	continuation := fs.Bool("continuation", false, "tell a scheduled run's agent started again to go on")
	dir := fs.String("state", defaultAgentState, "where the agent's end is recorded, beside its hooks' record")

	// THE COMMAND IS EVERYTHING AFTER THE FIRST "--", never read as this command's flags.
	i := slices.Index(args, "--")
	if i < 0 {
		i = len(args)
	}

	if err := cli.Parse(fs, args[:i]); err != nil {
		return err
	}

	if i >= len(args)-1 {
		return errors.New("name the agent's command after --")
	}

	argv := append([]string{}, args[i+1:]...)

	switch {
	case *path != "" && *continuation:
		return errors.New("a prompt and a continuation are never both given")
	case *continuation:
		argv = append(argv, "--", agentContinuation)
	}

	if *path != "" {
		prompt, err := readPrompt(*path, roots)
		if err != nil {
			return err
		}

		argv = append(argv, "--", prompt)
	}

	getenv := env.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}

	// CAUGHT, NEVER IGNORED: a signal this command ignores, the agent it starts would inherit
	// ignored; one it catches is the agent's default again once it runs. THIS COMMAND'S ALONE,
	// never the command line's too: its escalation would write a role's drain into the agent's
	// pane at a second terminate and exit, leaving no record, at a third. A terminate the command
	// line took first has ended its context, which is read below.
	stop := make(chan os.Signal, 4)
	signal.Reset(syscall.SIGTERM, syscall.SIGINT)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT)
	defer signal.Stop(stop)

	// A STOP THAT CAME BEFORE THIS COMMAND TOOK ITS SIGNALS, which ended the command line's
	// context, starts no agent either.
	var (
		ended agentExit
		err   error
	)

	if ctx.Err() != nil {
		ended.Stopped = true
	} else if ended, err = run(ctx, argv, os.Environ(), stop); err != nil {
		return err
	}

	// ONLY UNDER THE ATTEMPT ITS START GAVE IT: a command run by hand records nothing, and no
	// record of it is ever an attempt's.
	if attempt := getenv(envAgentAttempt); attemptRe.MatchString(attempt) {
		ended.Attempt, ended.At = attempt, time.Now().UTC()

		if err := writeAgentExit(*dir, ended); err != nil {
			_, _ = fmt.Fprintf(env.Stderr, "how the agent ended was not recorded: %v\n", err)
		}
	}

	switch {
	case ended.Signal != 0:
		return &cli.ExitError{Code: 128 + ended.Signal}
	case ended.Code != 0:
		return &cli.ExitError{Code: ended.Code}
	}

	return nil
}

// runAgent is agentRun on this process's own standard streams.
func runAgent(env cli.Env) agentRun {
	return func(ctx context.Context, argv, envv []string, stop <-chan os.Signal) (agentExit, error) {
		return runAgentChild(ctx, argv, envv, env.Stdin, env.Stdout, env.Stderr, stop, stopGrace, killGrace)
	}
}

// readPrompt is the prompt at path: a regular file root alone may write, opened without
// following a link or waiting on a FIFO, UTF-8 of at most maxAgentPrompt bytes with no NUL.
// Its words are never quoted.
func readPrompt(path string, roots func(iofs.FileInfo) bool) (string, error) {
	f, st, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return "", fmt.Errorf("read the scheduled run's prompt: %w", err)
	}
	defer f.Close()

	if !roots(st) {
		return "", fmt.Errorf("the scheduled run's prompt %s is not a file root alone may write", path)
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxAgentPrompt+1))
	if err != nil {
		return "", fmt.Errorf("read the scheduled run's prompt: %w", err)
	}

	prompt := string(raw)
	if len(raw) == 0 || len(raw) > maxAgentPrompt || !utf8.Valid(raw) || containsNUL(raw) {
		return "", fmt.Errorf("the scheduled run's prompt is not UTF-8 of 1 to %d bytes with no NUL", maxAgentPrompt)
	}

	return prompt, nil
}

func containsNUL(b []byte) bool {
	for _, c := range b {
		if c == 0 {
			return true
		}
	}

	return false
}

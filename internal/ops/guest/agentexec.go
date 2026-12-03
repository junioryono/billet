package guest

import (
	"errors"
	"flag"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"slices"
	"unicode/utf8"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/regularfile"
)

// agentExec is `billet guest agent exec --prompt FILE -- COMMAND...`: the agent's own command
// where a scheduled run's conversation begins (#1321). It reads the prompt its start left,
// root's, and becomes COMMAND with the prompt as its last argument after "--", so no shell
// quotes it and a prompt that begins with "-" is never read as a flag. It runs as the
// workspace's account, in the agent's tmux pane, with the environment the pane gave it.
func agentExec(env cli.Env, args []string, exec func(argv0 string, argv, envv []string) error,
	roots func(iofs.FileInfo) bool,
) error {
	fs := flag.NewFlagSet("billet guest agent exec", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)

	path := fs.String("prompt", defaultAgentPrompt, "the prompt its start left, root's")

	// THE COMMAND IS EVERYTHING AFTER THE FIRST "--", never read as this command's flags.
	i := slices.Index(args, "--")
	if i < 0 || i == len(args)-1 {
		return errors.New("name the agent's command after --")
	}

	if err := cli.Parse(fs, args[:i]); err != nil {
		return err
	}

	command := args[i+1:]

	prompt, err := readPrompt(*path, roots)
	if err != nil {
		return err
	}

	argv := append(append([]string{}, command...), "--", prompt)

	if err := exec(command[0], argv, os.Environ()); err != nil {
		return fmt.Errorf("start the agent: %w", err)
	}

	return nil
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

package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
)

// A FAILED COMMAND'S ERROR FOLLOWS THE MARK ITS PARENT HANDED IT (#1255), on a
// line of its own after a newline of its own, so a parent that keeps everything
// a billet says can tell the error from what came before it, even a last line
// with no newline; a value NewRefusalMark could not have made is never printed,
// and nothing is printed without one.
func TestMainWritesTheRefusalMarkBeforeAFailedCommandsError(t *testing.T) {
	t.Parallel()

	failed := errors.New("server state: the ledger refused the probe")
	tree := func(*Lifecycle) []Command {
		return []Command{{Name: "check", Run: func(context.Context, Env, []string) error { return failed }}}
	}

	mark := NewRefusalMark()
	if other := NewRefusalMark(); other == mark {
		t.Fatalf("two marks were the same: %q", mark)
	}

	// THE SHAPE IS A CONTRACT BETWEEN RELEASES: the one running an upgrade makes
	// the mark, and the candidate checks it.
	if !regexp.MustCompile(`^billet-refusal-[0-9a-f]{32}$`).MatchString(mark) {
		t.Fatalf("a mark is %q, not billet-refusal- and 32 lowercase hex digits", mark)
	}

	refusal := "billet: " + failed.Error() + "\n"

	for _, tc := range []struct {
		name string
		mark string
		want string
	}{
		{"a mark", mark, "\n" + mark + "\n" + refusal},
		{"a value that is not a mark", "echo-this-instead", refusal},
		{"a mark's prefix with a short token", "billet-refusal-abc", refusal},
		{"a mark in capitals", "BILLET-REFUSAL-0123456789abcdef0123456789abcdef", refusal},
		{"a token in capitals", "billet-refusal-0123456789ABCDEF0123456789abcdef", refusal},
		{"a token of the right length that is not hex", "billet-refusal-" + strings.Repeat("g", 32), refusal},
		{"no mark", "", refusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			if code := Main([]string{"check"}, Env{Stdout: &stdout, Stderr: &stderr, RefusalMark: tc.mark}, tree,
				func(int) {}); code != 1 {
				t.Errorf("Main answered %d, want 1", code)
			}

			if stderr.String() != tc.want {
				t.Errorf("Main printed %q, want %q", stderr.String(), tc.want)
			}
		})
	}

	// AND A COMMAND THAT SUCCEEDED SAYS NOTHING OF IT.
	var stdout, stderr bytes.Buffer

	ok := func(*Lifecycle) []Command {
		return []Command{{Name: "check", Run: func(context.Context, Env, []string) error { return nil }}}
	}

	Main([]string{"check"}, Env{Stdout: &stdout, Stderr: &stderr, RefusalMark: mark}, ok, func(int) {})

	if strings.Contains(stdout.String()+stderr.String(), mark) {
		t.Errorf("a command that succeeded printed the mark: %q %q", stdout.String(), stderr.String())
	}
}

// TAKEN, NOT READ: the mark leaves the process's environment, so nothing it
// starts inherits it, and it is what the process was handed.
func TestTakeRefusalMarkRemovesTheMarkFromTheEnvironment(t *testing.T) {
	mark := NewRefusalMark()
	t.Setenv(RefusalMarkEnv, mark)

	if got := TakeRefusalMark(); got != mark {
		t.Errorf("TakeRefusalMark answered %q, want %q", got, mark)
	}

	if value, set := os.LookupEnv(RefusalMarkEnv); set {
		t.Errorf("%s is still in the environment after it was taken: %q", RefusalMarkEnv, value)
	}

	if got := TakeRefusalMark(); got != "" {
		t.Errorf("a second take answered %q, want nothing", got)
	}
}

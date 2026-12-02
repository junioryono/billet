package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

// A FAILED COMMAND'S ERROR FOLLOWS THE MARK ITS PARENT HANDED IT (#1255), on a
// line of its own, so a parent that keeps everything a billet says can tell the
// error from what came before it; a value that is not a mark is never printed,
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

	for _, tc := range []struct {
		name   string
		getenv func(string) string
		want   string
	}{
		{"a mark", func(name string) string {
			if name == RefusalMarkEnv {
				return mark
			}

			return ""
		}, mark + "\nbillet: " + failed.Error() + "\n"},
		{"a value that is not a mark", func(string) string { return "echo-this-instead" },
			"billet: " + failed.Error() + "\n"},
		{"a mark's prefix with a short token", func(string) string { return "billet-refusal-abc" },
			"billet: " + failed.Error() + "\n"},
		{"no mark", func(string) string { return "" }, "billet: " + failed.Error() + "\n"},
		{"no environment", nil, "billet: " + failed.Error() + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			if code := Main([]string{"check"}, Env{Stdout: &stdout, Stderr: &stderr, Getenv: tc.getenv}, tree,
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

	Main([]string{"check"}, Env{Stdout: &stdout, Stderr: &stderr, Getenv: func(string) string { return mark }}, ok,
		func(int) {})

	if strings.Contains(stdout.String()+stderr.String(), mark) {
		t.Errorf("a command that succeeded printed the mark: %q %q", stdout.String(), stderr.String())
	}
}

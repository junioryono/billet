package guest

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// lockResult is what one start's ask for the lock came to.
type lockResult struct {
	unlock func()
	err    error
}

// asked asks for the lock on its own goroutine, so a regression to a blocking lock fails the
// test by its watchdog rather than hanging it.
func asked(ctx context.Context, attempt string) <-chan lockResult {
	got := make(chan lockResult, 1)

	go func() {
		unlock, err := lockAgentStart(ctx, attempt)
		got <- lockResult{unlock, err}
	}()

	return got
}

// A START HELD BACK BY ANOTHER WAITS NO LONGER THAN ITS BOUND, and one that waits is given
// the lock as soon as its holder lets go within that bound.
func TestAStartsLockIsWaitedForWithinItsBound(t *testing.T) {
	t.Parallel()

	attempt := filepath.Join(t.TempDir(), "agent-attempt")

	unlock, err := lockAgentStart(t.Context(), attempt)
	if err != nil {
		t.Fatal(err)
	}

	released := false
	release := func() {
		if !released {
			released = true

			unlock()
		}
	}
	defer release()

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	select {
	case r := <-asked(ctx, attempt):
		if !errors.Is(r.err, context.DeadlineExceeded) {
			t.Errorf("a second start while the first held the lock answered %v, want its bound", r.err)
		}
	case <-time.After(10 * time.Second):
		release()
		t.Fatal("a start held back by another waited past its bound")
	}

	// A WAITER GIVEN THE LOCK WHEN ITS HOLDER LETS GO, before its own bound.
	waiting := asked(t.Context(), attempt)

	time.Sleep(2 * agentLockPoll)

	// NOT GIVEN WHILE ITS HOLDER HOLDS IT, whenever the waiter first asked.
	select {
	case r := <-waiting:
		t.Fatalf("a waiter was given the lock while its holder held it: %v", r.err)
	default:
	}

	release()

	select {
	case r := <-waiting:
		if r.err != nil {
			t.Fatalf("the waiter was not given the lock once its holder let go: %v", r.err)
		}

		r.unlock()
	case <-time.After(10 * time.Second):
		t.Fatal("the waiter was never given the lock")
	}
}

// AN ATTEMPT IS WITHIN THE ACCOUNT'S DIRECTORY BY WHOLE COMPONENTS, AS THE KERNEL RESOLVES
// THEM: a child named "..attempt" is within, a sibling is not, and a link's alias of the
// directory is the directory.
func TestAnAttemptWithinTheStateIsJudgedByResolvedComponents(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	state := filepath.Join(root, "agent")

	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}

	alias := filepath.Join(root, "alias")
	if err := os.Symlink(state, alias); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		attempt, state string
		inside         bool
	}{
		"a sibling":              {filepath.Join(root, "agent-attempt"), state, false},
		"a child":                {filepath.Join(state, "attempt"), state, true},
		"a child named ..x":      {filepath.Join(state, "..attempt"), state, true},
		"the directory itself":   {state, state, true},
		"through a link's alias": {filepath.Join(alias, "attempt"), state, true},
		// --state ITSELF A LINK, which the start's MkdirAll and Chown follow to its target.
		"under a linked state's target": {filepath.Join(state, "attempt"), alias, true},
		"a state with a trailing slash": {filepath.Join(state, "attempt"), state + "/", true},
		"a sibling of a linked state":   {filepath.Join(root, "agent-attempt"), alias, false},
	} {
		inside, err := within(c.attempt, c.state)
		if err != nil || inside != c.inside {
			t.Errorf("%s: within = %t, %v, want %t", name, inside, err, c.inside)
		}
	}
}

// A START PAST ITS BOUND BEGINS NO ATTEMPT: the records and the identity that runs now stay
// as they were.
func TestAnExpiredStartBeginsNoAttempt(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	c := agentStartConfig{state: filepath.Join(dir, "agent"), attempt: filepath.Join(dir, "agent-attempt")}

	if err := os.Mkdir(c.state, 0o700); err != nil {
		t.Fatal(err)
	}

	record := filepath.Join(c.state, recordName(strings.Repeat("ab", 16)))
	for _, f := range []string{record, c.attempt} {
		if err := os.WriteFile(f, []byte(strings.Repeat("ab", 16)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := beginAttempt(ctx, c, io.Discard); !errors.Is(err, context.Canceled) {
		t.Errorf("an expired start's attempt answered %v, want its context's end", err)
	}

	if _, err := os.Stat(record); err != nil {
		t.Errorf("an expired start cleared the records: %v", err)
	}

	if raw, err := os.ReadFile(c.attempt); err != nil || string(raw) != strings.Repeat("ab", 16)+"\n" {
		t.Errorf("an expired start replaced the identity that runs now: %q, %v", raw, err)
	}
}

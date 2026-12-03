package guest

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// A START HELD BACK BY ANOTHER WAITS NO LONGER THAN ITS BOUND: the lock is asked again until
// its context ends, and the one that held it is let go of by its holder alone.
func TestAStartsLockIsWaitedForWithinItsBound(t *testing.T) {
	t.Parallel()

	attempt := filepath.Join(t.TempDir(), "agent-attempt")

	unlock, err := lockAgentStart(t.Context(), attempt)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()

	if _, err := lockAgentStart(ctx, attempt); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a second start while the first held the lock answered %v, want its bound", err)
	}

	// A FAILURE GUARD, never the condition: the wait above ended with its context.
	if waited := time.Since(start); waited > 10*time.Second {
		t.Errorf("the second start waited %v past its bound", waited)
	}

	unlock()

	again, err := lockAgentStart(t.Context(), attempt)
	if err != nil {
		t.Fatalf("the lock was not given once its holder let go: %v", err)
	}

	again()
}

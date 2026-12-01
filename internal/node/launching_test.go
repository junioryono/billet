package node

import (
	"context"
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
)

// heldLaunch is a provider whose launch waits to be released, and says when it has
// begun.
type heldLaunch struct {
	*fakeProvider

	entered chan struct{}
	release chan error
}

func (h *heldLaunch) Launch(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	h.entered <- struct{}{}
	if err := <-h.release; err != nil {
		return nil, err
	}

	return h.fakeProvider.Launch(ctx, spec)
}

// A LAUNCH IS IN PROGRESS, FOR A GUARDED HOST'S READING, FROM THE LEASE'S LAUNCHING
// UNTIL THE PROVIDER ANSWERS, and no longer, whether it started the guest or not
// (#754).
func TestALaunchCountsAsInProgressUntilTheProviderAnswers(t *testing.T) {
	for _, outcome := range []error{nil, errors.New("the provider refused")} {
		p := &heldLaunch{fakeProvider: &fakeProvider{kind: config.ProviderDocker},
			entered: make(chan struct{}), release: make(chan error)}
		a, host := newAllocatorWithHost(t)
		r := New(a, host, &fakeJIT{setID: 7}, p, nil)
		lease := assignedLease(t, a)

		if got := r.LaunchingMemory(); got != 0 {
			t.Fatalf("before any launch, %s in progress", got)
		}

		done := make(chan error, 1)
		go func() {
			done <- r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, RunID: 101, Event: "push"})
		}()

		<-p.entered
		if got := r.LaunchingMemory(); got != lease.Memory || got == 0 {
			t.Fatalf("while the provider works, %s in progress, want the lease's %s", got, lease.Memory)
		}

		p.release <- outcome
		<-done
		if got := r.LaunchingMemory(); got != 0 {
			t.Fatalf("after the provider answered %v, %s still in progress", outcome, got)
		}
	}
}

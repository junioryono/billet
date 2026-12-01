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

// A LEASE IS NAMED RUNNING ONLY ONCE THE PROVIDER HAS RETURNED ITS GUEST (#754): not
// while the provider works, and not after a launch it refused.
func TestALeaseIsNamedRunningOnlyOnceItsGuestIsReturned(t *testing.T) {
	for _, outcome := range []error{nil, errors.New("the provider refused")} {
		p := &heldLaunch{fakeProvider: &fakeProvider{kind: config.ProviderDocker},
			entered: make(chan struct{}), release: make(chan error)}
		a, host := newAllocatorWithHost(t)
		r := New(a, host, &fakeJIT{setID: 7}, p, nil)
		lease := assignedLease(t, a)

		done := make(chan error, 1)
		go func() {
			done <- r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, RunID: 101, Event: "push"})
		}()

		<-p.entered
		if got := r.RunningLeases(); len(got) != 0 {
			t.Fatalf("while the provider works, named %v running", got)
		}

		p.release <- outcome
		<-done
		got := r.RunningLeases()
		switch {
		case outcome == nil && (len(got) != 1 || got[0] != lease.ID):
			t.Fatalf("after the guest was returned, named %v, want [%s]", got, lease.ID)
		case outcome != nil && len(got) != 0:
			t.Fatalf("after a refused launch, named %v running", got)
		}
	}
}

// A GUEST A SWEEP HAS SEEN STOPPED IS NOT NAMED RUNNING, though its entry waits for
// its destroy.
func TestAGuestSeenStoppedIsNotNamedRunning(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, RunID: 101, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if got := r.RunningLeases(); len(got) != 1 {
		t.Fatalf("a launched guest was named %v", got)
	}

	r.mu.Lock()
	name := r.running[11].Name
	r.mu.Unlock()
	r.noteStopped([]*provider.Instance{{ID: name, Name: name, Ended: true}})
	if got := r.RunningLeases(); len(got) != 0 {
		t.Fatalf("a guest a sweep saw stopped was named %v", got)
	}

	// AND A LATER SWEEP THAT NO LONGER LISTS IT does not bring it back.
	r.noteStopped(nil)
	if got := r.RunningLeases(); len(got) != 0 {
		t.Fatalf("a guest seen stopped and then gone was named %v", got)
	}
}

// A STOPPED MARK GOES WITH ITS ENTRY on every path that removes one, an interruption
// included, so none outlives the guest it was about.
func TestAStoppedMarkGoesWithItsEntryOnAnInterruption(t *testing.T) {
	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	r.mu.Lock()
	name := r.running[11].Name
	r.mu.Unlock()
	r.noteStopped([]*provider.Instance{{ID: name, Name: name, Ended: true}})

	notice := &provider.InterruptionNotice{InstanceID: "instance-" + provider.InstanceName(lease.ID), Action: "terminate"}
	if err := r.handleInterruption(t.Context(), notice); err != nil {
		t.Fatalf("handleInterruption: %v", err)
	}

	r.mu.Lock()
	marks := len(r.everStopped)
	r.mu.Unlock()
	if marks != 0 {
		t.Fatalf("an interrupted guest left %d stopped marks", marks)
	}
}

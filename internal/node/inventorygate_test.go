package node

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
)

// errUnanswered is a control plane that did not answer a reconciliation.
var errUnanswered = errors.New("the control plane did not answer")

// answeringLedger is the allocator, whose reconciliation goes unanswered while down is
// set: a plane out of reach, which can say nothing about whose an instance is.
type answeringLedger struct {
	*alloc.Allocator

	down atomic.Bool
	// asked counts the reconciliations asked, answered or not.
	asked atomic.Int32
}

func (l *answeringLedger) Reconcile(ctx context.Context, node string, running []string) (int, error) {
	l.asked.Add(1)

	if l.down.Load() {
		return 0, errUnanswered
	}

	return l.Allocator.Reconcile(ctx, node, running)
}

// orphanOf launches a job on r and ends its lease, leaving its instance running: an
// orphan, which a sweep or a recovery destroys once its plane accepts the list.
func orphanOf(t *testing.T, a *alloc.Allocator, r *Runner) {
	t.Helper()

	lease := assignedLease(t, a)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	current, err := a.Lease(t.Context(), lease.ID)
	if err != nil {
		t.Fatalf("read the lease: %v", err)
	}

	if err := a.Release(t.Context(), lease.ID, current.Epoch, alloc.PhaseFailed); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

// AN ORPHAN IS HELD FOR WANT OF AN ANSWER, NOT LEFT (#1081). A sweep destroys an orphan
// only once its plane accepted the list it is in, and a plane that did not answer can
// say nothing about whose an instance is. So the sweep holds it, counts it in its result,
// and the first sweep after the plane answers destroys it.
func TestAnOrphanHeldForWantOfAnAnswerIsDestroyedOnceThePlaneAccepts(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	ledger := &answeringLedger{Allocator: a}
	r := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

	orphanOf(t, a, r)

	ledger.down.Store(true)

	err := r.Sweep(t.Context())
	if !errors.Is(err, errUnanswered) || !strings.Contains(err.Error(), "1 orphaned instance(s) held") {
		t.Fatalf("a sweep its plane did not answer returned %v, want the orphan held and counted", err)
	}

	if ledger.asked.Load() != 1 {
		t.Fatalf("the sweep asked its plane %d times, want once", ledger.asked.Load())
	}

	if len(p.live) != 1 || len(p.destroyAttempts) != 0 {
		t.Fatalf("a sweep destroyed an orphan its plane did not rule on: live %v, destroys asked %v", p.live,
			p.destroyAttempts)
	}

	ledger.down.Store(false)

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep once the plane answered: %v", err)
	}

	if len(p.live) != 0 {
		t.Fatalf("the orphan survived the first sweep its plane accepted: %v", p.live)
	}
}

// A RECOVERY OF A HOST LISTING NOTHING IS STILL THE PLANE'S ACCEPTANCE (#1081): it
// reports the empty list, and one the plane did not answer is a recovery not finished,
// since what a recovery that succeeds stands for is recorded on its strength.
func TestAnEmptyRecoveryStillAsksItsPlane(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{kind: config.ProviderDocker}
	a, host := newAllocatorWithHost(t)
	ledger := &answeringLedger{Allocator: a}
	ledger.down.Store(true)

	r := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

	if err := r.Recover(t.Context()); !errors.Is(err, errUnanswered) {
		t.Fatalf("an empty recovery its plane did not answer returned %v, want the unanswered report", err)
	}

	if ledger.asked.Load() != 1 || r.recovered.Load() {
		t.Fatalf("an empty recovery asked its plane %d times and recovered %v, want once and not",
			ledger.asked.Load(), r.recovered.Load())
	}

	ledger.down.Store(false)

	if err := r.Recover(t.Context()); err != nil || !r.recovered.Load() || ledger.asked.Load() != 2 {
		t.Fatalf("an empty recovery its plane accepted returned %v (recovered %v, asked %d times, want 2)",
			err, r.recovered.Load(), ledger.asked.Load())
	}
}

// A RECOVERY DESTROYS NOTHING FROM A LIST ITS PLANE DID NOT ACCEPT (#1081). The
// registration before it may have carried no list, so the recovery asks about its own:
// refused, because it names another node's job, or unanswered, it still adopts the job
// the ledger charges this node, which keeps that job's lease renewed, holds the orphan,
// and fails, so the node takes no work and registers again. Once the plane accepts, the
// same recovery destroys the orphan and keeps the job.
func TestARecoveryDestroysNothingFromAListItsPlaneDidNotAccept(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		// foreign puts another node's running job on this host beside the orphan.
		foreign bool
		want    error
	}{
		{name: "refused", foreign: true, want: alloc.ErrChargedElsewhere},
		{name: "unanswered", want: errUnanswered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p := &fakeProvider{kind: config.ProviderDocker}
			a, host := newAllocatorWithHost(t)
			ledger := &answeringLedger{Allocator: a}
			first := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

			orphanOf(t, a, first)

			// THIS NODE'S OWN JOB, still running, its lease open.
			own := assignedLease(t, a)
			if err := first.Launch(t.Context(), own, dockerSpec(), Job{RequestID: 12, Event: "push"}); err != nil {
				t.Fatalf("Launch: %v", err)
			}

			var foreign *alloc.Lease

			if tc.foreign {
				if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{Name: "other-host",
					Provider: config.ProviderDocker, VCPU: testNodeVCPU, Memory: testNodeMemory}); err != nil {
					t.Fatalf("RegisterNode: %v", err)
				}

				foreign = assignedLease(t, a)

				if err := a.Bind(t.Context(), foreign.ID, foreign.Epoch, "other-host"); err != nil {
					t.Fatalf("Bind: %v", err)
				}

				if err := a.Advance(t.Context(), foreign.ID, foreign.Epoch, alloc.PhaseLaunching); err != nil {
					t.Fatalf("Advance: %v", err)
				}

				p.add(&provider.Instance{ID: "theirs", Name: provider.InstanceName(foreign.ID), Running: true})
			}

			ledger.down.Store(!tc.foreign)

			restarted := New(ledger, host, &fakeJIT{setID: 7}, p, nil)

			err := restarted.Recover(t.Context())
			if !errors.Is(err, tc.want) {
				t.Fatalf("a recovery its plane did not accept returned %v, want %v", err, tc.want)
			}

			wantLive := 2
			if tc.foreign {
				wantLive = 3
			}

			if len(p.destroyAttempts) != 0 || len(p.live) != wantLive {
				t.Fatalf("a recovery its plane did not accept destroyed %v (live %v)", p.destroyAttempts, p.live)
			}

			// ITS OWN JOB IS ADOPTED ALL THE SAME, and only its own.
			if !restarted.Holding() || !strings.Contains(err.Error(), "1 adopted") {
				t.Fatalf("a recovery its plane did not accept adopted nothing of its own: holding %v, %v",
					restarted.Holding(), err)
			}

			if restarted.recovered.Load() {
				t.Fatal("a recovery that failed counted as recovered")
			}

			if held := restarted.heldLeases(); len(held) != 1 || !held[own.ID] {
				t.Fatalf("a recovery its plane did not accept holds %v, want this node's own job alone", held)
			}

			// THE JOB STOPS BEFORE THE NEXT RECOVERY: it is in custody, so the tend settles
			// it, and no recovery releases it as an orphan's failure.
			p.stop(provider.InstanceName(own.ID))

			// ACCEPTED, the same recovery destroys the orphan; another node's job, once
			// it has ended there, is an orphan too.
			ledger.down.Store(false)

			if foreign != nil {
				current, err := a.Lease(t.Context(), foreign.ID)
				if err != nil {
					t.Fatalf("read the lease: %v", err)
				}

				if err := a.Release(t.Context(), foreign.ID, current.Epoch, alloc.PhaseFailed); err != nil {
					t.Fatalf("Release: %v", err)
				}
			}

			if err := restarted.Recover(t.Context()); err != nil {
				t.Fatalf("Recover once the plane accepted: %v", err)
			}

			if _, kept := p.live[provider.InstanceName(own.ID)]; !kept || len(p.live) != 1 {
				t.Fatalf("the recovery its plane accepted left %v, want only this node's own job", p.live)
			}

			if !restarted.heldLeases()[own.ID] {
				t.Fatal("the recovery its plane accepted took this node's stopped job out of custody")
			}

			if lease, err := a.Lease(t.Context(), own.ID); err != nil || lease == nil {
				t.Fatalf("the recovery released this node's stopped job's lease: %+v, %v", lease, err)
			}
		})
	}
}

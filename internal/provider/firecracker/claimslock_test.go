package firecracker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// holdClaimsFlock takes the claims flock through a descriptor of its own, as another
// process sharing the chroot base would, and answers how to let it go.
func holdClaimsFlock(t *testing.T, p *Provider) func() {
	t.Helper()

	lock, err := os.OpenFile(filepath.Join(p.cfg.ChrootBase, ".billet-claims.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatalf("open the claims lock: %v", err)
	}

	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatalf("hold the claims lock: %v", err)
	}

	var once sync.Once

	release := func() { once.Do(func() { _ = lock.Close() }) }
	t.Cleanup(release)

	return release
}

// holdClaimsGate takes this process's claims gate alone, leaving the flock free.
func holdClaimsGate(t *testing.T, p *Provider) func() {
	t.Helper()

	gate := p.claimsGateOf()
	if err := gate.Acquire(t.Context(), 1); err != nil {
		t.Fatalf("hold the claims gate: %v", err)
	}

	var once sync.Once

	release := func() { once.Do(func() { gate.Release(1) }) }
	t.Cleanup(release)

	return release
}

// withinWatchdog runs wait, and if it has not returned within bound lets go of what it is
// waiting behind and fails, joining it either way: a wait that ignores its deadline is
// said, never left hanging until the binary's timeout.
func withinWatchdog[T any](t *testing.T, bound time.Duration, release func(), wait func() T) T {
	t.Helper()

	done := make(chan T, 1)

	go func() { done <- wait() }()

	select {
	case got := <-done:
		return got
	case <-time.After(bound):
		release()
	}

	// JOINED IF THE RELEASE ENDS IT, and said either way: a wait stuck on something the
	// release does not reach is left behind with the failure, never waited for.
	select {
	case <-done:
		t.Fatalf("the wait went on %s past its deadline, until its holder let go", bound)
	case <-time.After(bound):
		t.Fatalf("the wait went on %s past its deadline, and %s more once its holder let go", bound, bound)
	}

	var zero T

	return zero
}

// THE CLAIMS LOCK IS WAITED FOR WITHIN ITS CALLER'S DEADLINE, NEVER PAST IT (#1266).
//
// Another holder that stalls, a launch behind a slow `ip` or a process wedged on a hung
// filesystem, would otherwise hold a destroy past its command's bound with no answer for
// the control plane. Each holder is tried alone: the flock another process holds, and
// this process's own gate in front of it.
func TestTheClaimsLockIsWaitedForOnlyWithinItsCallersDeadline(t *testing.T) {
	t.Parallel()

	for _, held := range []struct {
		name string
		hold func(t *testing.T, p *Provider) func()
	}{
		{"by another process's flock", holdClaimsFlock},
		{"by this process's gate", holdClaimsGate},
	} {
		t.Run(held.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			release := held.hold(t, h.p)

			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()

			err := withinWatchdog(t, 10*time.Second, release, func() error {
				unlock, err := h.p.lockClaims(ctx)
				if err == nil {
					unlock()
				}

				return err
			})

			if err == nil {
				t.Fatal("the claims lock was taken while another held it")
			}

			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "claims lock") {
				t.Fatalf("lockClaims = %v, want the caller's deadline on the claims lock", err)
			}

			// AND ONCE THE HOLDER LETS GO, IT IS TAKEN: the refusal left nothing held.
			release()

			// WITHIN A DEADLINE OF ITS OWN, so a refusal that left the gate held fails here
			// rather than hanging the package.
			again, cancelAgain := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancelAgain()

			unlock, err := h.p.lockClaims(again)
			if err != nil {
				t.Fatalf("lockClaims once the holder let go: %v", err)
			}

			unlock()
		})
	}
}

// A TAP NAME THAT COULD NOT BE JUDGED STAYS CLAIMED (#1266): removeTap that cannot take the
// claims lock within its deadline answers the name as one to keep, and deletes nothing.
func TestATapRemovalThatCannotTakeTheClaimsLockKeepsItsName(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	inst, _ := h.launch(t)

	res, err := resourcesOf(h.p.jailFor(inst.Name))
	if err != nil {
		t.Fatalf("resourcesOf: %v", err)
	}

	release := holdClaimsFlock(t, h.p)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	type answer struct {
		keep resources
		err  error
	}

	got := withinWatchdog(t, 10*time.Second, release, func() answer {
		keep, err := h.p.removeTap(ctx, res, h.p.jailFor(inst.Name).id)

		return answer{keep, err}
	})

	if !errors.Is(got.err, context.DeadlineExceeded) {
		t.Fatalf("removeTap under a held claims lock = %v, want the caller's deadline", got.err)
	}

	if got.keep.Tap != res.Tap {
		t.Errorf("removeTap that could not judge %s answered %q to keep, want the name kept", res.Tap, got.keep.Tap)
	}

	h.mu.Lock()
	_, present := h.devices[res.Tap]
	h.mu.Unlock()

	if !present {
		t.Errorf("removeTap deleted %s without the claims lock", res.Tap)
	}
}

// A DESTROY THAT COULD NOT TAKE THE CLAIMS LOCK IS NOT A PROOF (#1266): it answers its
// caller's deadline on that lock as an error, so the compute stays charged.
func TestADestroyThatCannotTakeTheClaimsLockAnswersCouldNotTell(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	inst, _ := h.launch(t)

	release := holdClaimsFlock(t, h.p)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	err := withinWatchdog(t, 10*time.Second, release, func() error {
		_, err := h.p.Destroy(ctx, inst.Name)

		return err
	})

	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "claims lock") {
		t.Fatalf("Destroy under a held claims lock = %v, want the caller's deadline on the claims lock", err)
	}

	// A LATER DESTROY THAT GETS THE LOCK FINISHES IT.
	release()

	again, cancelAgain := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancelAgain()

	if _, err := h.p.Destroy(again, inst.Name); err != nil {
		t.Fatalf("Destroy once the lock was free: %v", err)
	}
}

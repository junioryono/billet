package firecracker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

// THE CLAIMS LOCK IS WAITED FOR WITHIN ITS CALLER'S DEADLINE, NEVER PAST IT (#1266).
//
// Another holder that stalls, a launch behind a slow `ip` or a process wedged on a hung
// filesystem, would otherwise hold a destroy past its command's bound with no answer for
// the control plane. Each holder is tried: the flock another process holds, and this
// process's own gate in front of it.
func TestTheClaimsLockIsWaitedForOnlyWithinItsCallersDeadline(t *testing.T) {
	t.Parallel()

	for _, held := range []struct {
		name string
		hold func(t *testing.T, p *Provider) func()
	}{
		{"by another process's flock", holdClaimsFlock},
		{"by this process", func(t *testing.T, p *Provider) func() {
			t.Helper()

			unlock, err := p.lockClaims(t.Context())
			if err != nil {
				t.Fatalf("lockClaims: %v", err)
			}

			var once sync.Once

			release := func() { once.Do(unlock) }
			t.Cleanup(release)

			return release
		}},
	} {
		t.Run(held.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			release := held.hold(t, h.p)

			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()

			began := time.Now()

			unlock, err := h.p.lockClaims(ctx)
			if err == nil {
				unlock()
				t.Fatal("the claims lock was taken while another held it")
			}

			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("lockClaims = %v, want the caller's deadline", err)
			}

			// A FAILURE GUARD, NOT THE CONDITION: the deadline above is what ended the wait.
			if waited := time.Since(began); waited > 10*time.Second {
				t.Fatalf("lockClaims waited %s past a 100ms deadline", waited)
			}

			// AND ONCE THE HOLDER LETS GO, IT IS TAKEN: the refusal left nothing held.
			release()

			unlock, err = h.p.lockClaims(t.Context())
			if err != nil {
				t.Fatalf("lockClaims once the holder let go: %v", err)
			}

			unlock()
		})
	}
}

// A DESTROY THAT COULD NOT TAKE THE CLAIMS LOCK IS NOT A PROOF (#1266): it answers its
// caller's deadline as an error, so the compute stays charged, and the device name it
// could not judge stays claimed for the Destroy that can.
func TestADestroyThatCannotTakeTheClaimsLockAnswersCouldNotTell(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	inst, _ := h.launch(t)

	res, err := resourcesOf(h.p.jailFor(inst.Name))
	if err != nil {
		t.Fatalf("resourcesOf: %v", err)
	}

	release := holdClaimsFlock(t, h.p)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()

	began := time.Now()

	if _, err := h.p.Destroy(ctx, inst.Name); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Destroy under a held claims lock = %v, want the caller's deadline", err)
	}

	if waited := time.Since(began); waited > 10*time.Second {
		t.Fatalf("Destroy waited %s past a 200ms deadline", waited)
	}

	claim := filepath.Join(h.p.claimsDir("taps"), res.Tap)
	if _, err := os.Stat(claim); err != nil {
		t.Fatalf("the device name %s was given back by a destroy that could not judge it: %v", res.Tap, err)
	}

	// A LATER DESTROY THAT GETS THE LOCK FINISHES IT.
	release()

	if _, err := h.p.Destroy(t.Context(), inst.Name); err != nil {
		t.Fatalf("Destroy once the lock was free: %v", err)
	}

	if _, err := os.Stat(claim); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the device name %s is still claimed after the destroy that finished (%v)", res.Tap, err)
	}
}

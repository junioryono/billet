package guest

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/agentguest"
	"github.com/junioryono/billet/internal/guestcheckout"
)

// suspendWorkloads is what a suspension's barrier acts on in this guest (#514): its
// applications through cgroup v2's freezer, the owner's home mounted at home for owner
// from the document held keeps, and the clock.
type suspendWorkloads struct {
	apps  *guestcheckout.AppsFreezer
	home  string
	owner agentguest.HomeOwner
	held  heldHome
	// homeOps is held by one home operation at a time, FROM ITS START UNTIL THE KERNEL HAS
	// RETURNED, whatever became of the caller that asked: an unmount or a mount on a home's
	// network filesystem can outlive its bound, and one asked next must not run beside it.
	homeOps chan struct{}
}

func newSuspendWorkloads(home string, owner agentguest.HomeOwner, held heldHome) suspendWorkloads {
	return suspendWorkloads{apps: &guestcheckout.AppsFreezer{}, home: home, owner: owner, held: held,
		homeOps: make(chan struct{}, 1)}
}

var _ guestcheckout.Workloads = suspendWorkloads{}

func (w suspendWorkloads) Freeze(ctx context.Context) error { return w.apps.Freeze(ctx) }

func (w suspendWorkloads) Thaw(ctx context.Context) error { return w.apps.Thaw(ctx) }

// errHomeBusy is a home operation that could not begin within its bound, since an earlier
// one is still in the kernel.
var errHomeBusy = errors.New("an earlier operation on the owner's home has not returned")

// homeOp runs op once no earlier one holds the home, and answers within ctx: an op that
// outlives ctx is answered as ctx's error and holds the home until it returns.
func (w suspendWorkloads) homeOp(ctx context.Context, op func() error) error {
	select {
	case w.homeOps <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", errHomeBusy, ctx.Err())
	}

	done := make(chan error, 1)

	go func() {
		defer func() { <-w.homeOps }()

		done <- op()
	}()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("the operation on the owner's home did not return within its bound, and holds it until "+
			"it does: %w", ctx.Err())
	}
}

// UnmountHome unmounts the owner's home: one that was never mounted is nothing to do, and
// one whose kind cannot be told answers the error agentguest gives for it. ONLY ONE THAT
// CAN BE MOUNTED BACK: a kept document that cannot be read refuses the unmount, so an
// aborted suspend never leaves its workspace without the home it had. The receiver keeps
// the document before it mounts, so a home this guest mounted always has one.
func (w suspendWorkloads) UnmountHome(ctx context.Context) error {
	if _, _, err := w.held.document(); err != nil {
		return fmt.Errorf("the home's kept document, which an aborted suspend mounts it from: %w", err)
	}

	return w.homeOp(ctx, func() error { return agentguest.Unmount(w.home) })
}

// RemountHome mounts the owner's home again from the kept document: none kept is a guest
// that was never handed a home, and nothing to do; one mounted already is left as it is.
func (w suspendWorkloads) RemountHome(ctx context.Context) error {
	document, kept, err := w.held.document()
	if err != nil || !kept {
		return err
	}

	home, err := agentauth.ParseGuestHome(document)
	if err != nil {
		return errors.New("the home's kept document is not one this guest mounts")
	}

	return w.homeOp(ctx, func() error { return agentguest.MountHome(home, w.home, w.owner) })
}

func (w suspendWorkloads) SetClock(t time.Time) error { return setClock(t) }

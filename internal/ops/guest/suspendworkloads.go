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
	apps  guestcheckout.AppsFreezer
	home  string
	owner agentguest.HomeOwner
	held  heldHome
}

var _ guestcheckout.Workloads = suspendWorkloads{}

func (w suspendWorkloads) Freeze(ctx context.Context) error { return w.apps.Freeze(ctx) }

func (w suspendWorkloads) Thaw(ctx context.Context) error { return w.apps.Thaw(ctx) }

// UnmountHome unmounts the owner's home: one that was never mounted is nothing to do, and
// one whose kind cannot be told answers the error agentguest gives for it. ONLY ONE THAT
// CAN BE MOUNTED BACK: a held document that cannot be read refuses the unmount, so an
// aborted suspend never leaves its workspace without the home it had.
func (w suspendWorkloads) UnmountHome(context.Context) error {
	if _, _, err := w.held.document(); err != nil {
		return fmt.Errorf("the home's kept document, which an aborted suspend mounts it from: %w", err)
	}

	return agentguest.Unmount(w.home)
}

// RemountHome mounts the owner's home again from the kept document: none kept is a guest
// that was never handed a home, and nothing to do; one mounted already is left as it is.
func (w suspendWorkloads) RemountHome(context.Context) error {
	document, kept, err := w.held.document()
	if err != nil || !kept {
		return err
	}

	home, err := agentauth.ParseGuestHome(document)
	if err != nil {
		return errors.New("the home's kept document is not one this guest mounts")
	}

	return agentguest.MountHome(home, w.home, w.owner)
}

func (w suspendWorkloads) SetClock(t time.Time) error { return setClock(t) }

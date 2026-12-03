package guest

import (
	"context"
	"time"

	"github.com/junioryono/billet/internal/agentguest"
	"github.com/junioryono/billet/internal/guestcheckout"
)

// suspendWorkloads is what a suspension's barrier acts on in this guest (#514): its
// applications through cgroup v2's freezer, the owner's home mounted at home, and the
// clock.
type suspendWorkloads struct {
	apps guestcheckout.AppsFreezer
	home string
}

var _ guestcheckout.Workloads = suspendWorkloads{}

func (w suspendWorkloads) Freeze(ctx context.Context) error { return w.apps.Freeze(ctx) }

func (w suspendWorkloads) Thaw(ctx context.Context) error { return w.apps.Thaw(ctx) }

// UnmountHome unmounts the owner's home: one that was never mounted is nothing to do, and
// one whose kind cannot be told answers the error agentguest gives for it.
func (w suspendWorkloads) UnmountHome(context.Context) error { return agentguest.Unmount(w.home) }

func (w suspendWorkloads) SetClock(t time.Time) error { return setClock(t) }

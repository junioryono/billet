package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

// A workspace's owner's credential home (#513): every start of a workspace on a
// deployment whose workspaces have homes carries one, and a workspace never starts
// without it. An EFS home (#1176, #1177) carries a credential the control plane mints for
// the owner's one access point, which lasts an hour: it is minted again and delivered
// before it lapses, and again to a node whose process is not the one that was given it,
// since the node holds it in memory only.

// Homes makes a workspace's home delivery.
type Homes interface {
	// Backend is the deployment's homes backend (config.HomesCephFS or config.HomesEFS).
	Backend() string
	// Home is the home a start or a renewal of ws's compute cmp carries. An error
	// wrapping ErrHomeRefused is a workspace that can never be given its home as things
	// stand (an owner not recorded by GitHub's ids, a range with no uid left), whose start
	// is ended; any other is could-not-tell, on which the start waits and nothing is sent.
	Home(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute) (nodeapi.HomeDelivery, error)
	// RenewAfter is how long after its delivery a home is made and delivered again: an EFS
	// credential's, zero for a home that never lapses.
	RenewAfter() time.Duration
}

// ErrHomeRefused is a workspace that can never be given its home as things stand.
var ErrHomeRefused = errors.New("workspacectl: the workspace cannot be given its owner's home")

// WithHomes gives every workspace's start its owner's home. Without it no workspace is
// given one.
func WithHomes(h Homes) Option { return func(c *Controller) { c.homes = h } }

const (
	// homeMakeBound bounds one home's making (an access point's proof and a mint), and
	// homeDeliverBound its delivery.
	homeMakeBound    = time.Minute
	homeDeliverBound = time.Minute
	// homeRetry is how long a renewal that failed first waits before it is asked again;
	// each further failure doubles it, up to homeRetryMax, so a home that keeps failing
	// costs a ledger write, EFS and STS a few times an hour rather than every pass.
	homeRetry    = 30 * time.Second
	homeRetryMax = 5 * time.Minute
	// homeRenewBudget bounds the renewals one pass makes, by the wall clock; what is left
	// is taken first on the next.
	homeRenewBudget = 2 * time.Minute
)

// computeHome is what this process knows of one workspace compute's home: when it was
// last delivered and to which process, and when a renewal that failed is asked again.
// It holds no credential: the node keeps that, and this process mints a fresh one.
type computeHome struct {
	// deliveredAt is when the home the guest's node holds was made, from before its
	// mint, so a renewal is never later than the credential allows.
	deliveredAt time.Time
	incarnation string
	retryAt     time.Time
	failures    int
}

func (*computeHome) String() string   { return "workspacectl.computeHome{}" }
func (*computeHome) GoString() string { return "workspacectl.computeHome{}" }

func (*computeHome) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, "workspacectl.computeHome{}"); err != nil {
		return
	}
}

func (*computeHome) LogValue() slog.Value { return slog.StringValue("workspacectl.computeHome{}") }

// startHome is the home a start of ws's compute carries, and when it was made. nil and
// ready is a deployment that gives no home; not ready is could-not-tell, on which the
// start waits; an error is a start that must end, its home refused.
func (c *Controller) startHome(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	target nodeplane.WorkspaceTarget,
) (*nodeapi.WorkspaceDelivery, time.Time, bool, error) {
	if c.homes == nil {
		// A DEPLOYMENT THAT GIVES HOMES AND NOTHING HERE TO MAKE ONE (a backend this build
		// makes none of yet) holds every start: a workspace never starts without its home.
		if c.cfg != nil && c.cfg.Homes != nil {
			c.log.Warn("a workspace's start waits: this control plane makes no home of the configured backend",
				"workspace", ws.ID, "compute", cmp.ID, "backend", c.cfg.Homes.Backend)

			return nil, time.Time{}, false, nil
		}

		return nil, time.Time{}, true, nil
	}

	// A PROCESS BELOW THE HOMES' WIRE IS SENT NO START: a node that runs workspaces on a
	// deployment with homes is placed one only once its registration listed the backend,
	// which only a node at the wire can, so this is a node re-registered lower since, which
	// may be upgraded again.
	if target.Wire < nodeapi.VersionHomes {
		return nil, time.Time{}, false, nil
	}

	// NOR TO ONE THAT NO LONGER SAYS IT ATTACHES THE BACKEND: placement chose it when it
	// did, and a home with its credential goes only to a process that says it now.
	if !target.ServesHome(c.homes.Backend()) {
		return nil, time.Time{}, false, fmt.Errorf("%w: its node %s does not attach %s homes", ErrHomeRefused,
			target.Node, c.homes.Backend())
	}

	made := c.now()

	makeCtx, cancel := context.WithTimeout(ctx, homeMakeBound)
	defer cancel()

	home, err := c.homes.Home(makeCtx, ws, cmp)

	switch {
	case errors.Is(err, ErrHomeRefused):
		return nil, time.Time{}, false, err
	case err != nil:
		c.log.Warn("a workspace's home could not be made, so its start waits", "workspace", ws.ID,
			"compute", cmp.ID, "error", err)

		return nil, time.Time{}, false, nil
	}

	return &nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryHome, Home: &home}, made, true, nil
}

// startedWithHome records that a start carrying deliveries, its home made at made, was
// answered OK by the process incarnation: its home is attached, and renewed from when it
// was made.
func (c *Controller) startedWithHome(cmp workspace.Compute, deliveries nodeapi.WorkspaceDeliveries, made time.Time,
	incarnation string,
) {
	if !deliveries.Has(nodeapi.DeliveryHome) {
		return
	}

	c.homesState[cmp.ID] = &computeHome{deliveredAt: made, incarnation: incarnation}
}

// renewHomes delivers every running workspace's home again when it is due: its renewal
// point passed, a process other than the one given it now registered for its node, or
// this process never delivered it (a controller that started since). Within a time
// budget, taking the computes in turn across passes. A home that never lapses is never
// renewed.
func (c *Controller) renewHomes(ctx context.Context) error {
	if c.homes == nil || c.homes.RenewAfter() <= 0 {
		return nil
	}

	open, err := c.alloc.OpenWorkspaceComputes(ctx)
	if err != nil {
		return err
	}

	var running []workspace.Compute

	ids := make(map[string]bool, len(open))

	for idx := range open {
		ids[open[idx].ID] = true

		if open[idx].Kind == workspace.KindWorkspace && open[idx].Phase == workspace.PhaseRunning {
			running = append(running, open[idx])
		}
	}

	for id := range c.homesState {
		if !ids[id] {
			delete(c.homesState, id)
		}
	}

	if len(running) == 0 {
		return nil
	}

	var (
		errs  []error
		spent time.Duration
	)

	first := c.homesNext % len(running)

	for i := range running {
		if spent > homeRenewBudget {
			c.homesNext = (first + i) % len(running)

			break
		}

		cmp := running[(first+i)%len(running)]
		began := time.Now()
		err := c.renewHome(ctx, cmp)
		spent += time.Since(began)

		if err != nil {
			errs = append(errs, fmt.Errorf("compute %s: %w", cmp.ID, err))
		}
	}

	return errors.Join(errs...)
}

// renewHome is renewHomes for one running workspace compute.
func (c *Controller) renewHome(ctx context.Context, cmp workspace.Compute) error {
	ws, err := c.alloc.Workspace(ctx, cmp.WorkspaceID)
	if err != nil {
		return err
	}

	// ONLY A RUNNING WORKSPACE'S CURRENT VMM, and one no suspend or destroy is asked of: a
	// starting one is given its home by its start, and one about to stop is given nothing
	// new.
	if ws.CurrentCompute != cmp.ID || ws.State != workspace.StateRunning ||
		ws.Request == workspace.RequestSuspend || ws.Request == workspace.RequestDestroy {
		return nil
	}

	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok || target.Wire < nodeapi.VersionHomes {
		return nil
	}

	// A PROCESS THAT NO LONGER SAYS IT ATTACHES THE BACKEND IS SENT NO CREDENTIAL: its
	// guest's home lapses, which is said every pass until its node says it again.
	if !target.ServesHome(c.homes.Backend()) {
		return fmt.Errorf("its node %s no longer attaches %s homes, so its home is not renewed", cmp.Node,
			c.homes.Backend())
	}

	now := c.now()
	st := c.homesState[cmp.ID]

	switch {
	case st != nil && now.Before(st.retryAt):
		return nil
	case st != nil && st.incarnation == target.Incarnation && now.Before(st.deliveredAt.Add(c.homes.RenewAfter())):
		return nil
	}

	makeCtx, cancel := context.WithTimeout(ctx, homeMakeBound)
	home, err := c.homes.Home(makeCtx, ws, cmp)

	cancel()

	deliveries := nodeapi.WorkspaceDeliveries{{Kind: nodeapi.DeliveryHome, Home: &home}}

	if err != nil {
		c.homeFailed(cmp.ID, now)

		return fmt.Errorf("make the home again: %w", err)
	}

	deliverCtx, cancelDeliver := context.WithTimeout(ctx, homeDeliverBound)
	defer cancelDeliver()

	res, _, err := c.Ask(deliverCtx, cmp.Node, nodeapi.CommandWorkspaceDeliver, nodeapi.WorkspaceCommand{
		Compute: cmp.ID, Provider: cmp.Provider, Workspace: ws.ID, Repository: ws.Repository,
		Deliveries: deliveries,
	}, nodeplane.WorkspaceDispatch{Provider: cmp.Provider, MinWire: nodeapi.VersionHomes})

	switch {
	case err != nil:
		c.homeFailed(cmp.ID, now)

		return fmt.Errorf("deliver the home again: %w", err)
	case !res.OK:
		c.homeFailed(cmp.ID, now)

		// SCRUBBED: a node or backend that quoted the credential it was given would
		// otherwise put it in this process's log.
		return fmt.Errorf("deliver the home again: the node answered %s", scrubbed(res.Error, deliveries))
	}

	c.homesState[cmp.ID] = &computeHome{deliveredAt: now, incarnation: target.Incarnation}

	return nil
}

// homeFailed keeps what was known of a compute's home and asks again after homeRetry,
// doubled for each failure in a row, up to homeRetryMax.
func (c *Controller) homeFailed(compute string, now time.Time) {
	st := c.homesState[compute]
	if st == nil {
		st = &computeHome{}
		c.homesState[compute] = st
	}

	wait := homeRetry << min(st.failures, 4)
	st.failures++
	st.retryAt = now.Add(min(wait, homeRetryMax))
}

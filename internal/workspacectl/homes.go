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
	// Current is nil while what home, made earlier, rests on still holds (the EFS file
	// system's proof it was minted under), so it may be sent again; an error makes it again.
	Current(ctx context.Context, home nodeapi.HomeDelivery) error
	// Named is ws's home as a destroy names it, with no credential: its backend, its owner
	// and, for EFS, its access point, so its node lets go of what it attached. ok false is a
	// workspace never given one (an owner not recorded by GitHub's ids, or no access point
	// made); an error is could-not-tell, on which the destroy waits.
	Named(ctx context.Context, ws workspace.Workspace) (home nodeapi.HomeDelivery, ok bool, err error)
	// Probe is what every node attaching the backend's homes proves its reach with
	// (#1184): billet's own check access point and a credential that mounts it and writes
	// nothing. Nil is a backend whose nodes are probed no such way; an error is
	// could-not-tell, and no node is asked this pass.
	Probe(ctx context.Context) (*nodeapi.HomeProbe, error)
}

// ErrHomeRefused is a workspace that can never be given its home as things stand.
var ErrHomeRefused = errors.New("workspacectl: the workspace cannot be given its owner's home")

// WithHomes gives every workspace's start its owner's home. Without it no workspace is
// given one.
func WithHomes(h Homes) Option { return func(c *Controller) { c.homes = h } }

// namedHome is the home a destroy of cmp names, nil for none: only a workspace's VMM on a
// deployment with homes, to a process at the homes' wire. A HINT: the node lets go of what
// its own record says it attached, whatever the destroy names, so a destroy is never held
// for it.
func (c *Computes) namedHome(ctx context.Context, cmp workspace.Compute, wire int) (*nodeapi.HomeDelivery, error) {
	if c.homes == nil || cmp.Kind != workspace.KindWorkspace || wire < nodeapi.VersionHomes {
		return nil, nil //nolint:nilnil // no home named is a state, not an error
	}

	ws, err := c.ledger.Workspace(ctx, cmp.WorkspaceID)
	if err != nil {
		return nil, err
	}

	home, ok, err := c.homes.Named(ctx, ws)
	if err != nil || !ok {
		return nil, err
	}

	// A HINT THE PLANE WOULD REFUSE IS NONE, so a destroy or a removal is never held for it:
	// its node decides by its own record.
	if err := home.CheckNamed(); err != nil {
		return nil, fmt.Errorf("the workspace's home is not one a destroy names: %w", err)
	}

	return &home, nil
}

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
	// is taken first on the next. homeStartBudget bounds what one pass's starts wait on
	// their homes' making the same way, so a backlog of starts on an EFS or STS that
	// stalls never holds a running guest's renewal past its credential's hour.
	homeRenewBudget = 2 * time.Minute
	homeStartBudget = 2 * time.Minute
	// homeStartCache is how long a home made for a start that was not answered is sent
	// again rather than made again: short, so a file system whose policy was removed
	// meanwhile is proved again before long.
	homeStartCache = 2 * time.Minute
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
	// failedIncarnation is the process the last failure was asking for: a process that
	// registered since holds nothing, and is asked at once whatever the backoff.
	failedIncarnation string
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

	// NOR TO ONE THAT DOES NOT SAY NOW THAT IT ATTACHES THE BACKEND: placement chose it when
	// it did, and a home with its credential goes only to a process that says it. The start
	// waits, as it does for a node a version behind, since the node may say it again.
	if !target.ServesHome(c.homes.Backend()) {
		c.log.Warn("a workspace's start waits: its node does not attach the deployment's homes", "workspace", ws.ID,
			"compute", cmp.ID, "node", target.Node, "backend", c.homes.Backend())

		return nil, time.Time{}, false, nil
	}

	made := c.now()

	// A HOME MADE FOR THIS START A MOMENT AGO IS SENT AGAIN, as a token is, so a start that
	// keeps going undelivered does not mint every pass; and it spends nothing of the pass.
	if cached, ok := c.startHomes[cmp.ID]; ok && c.homes.RenewAfter() > 0 &&
		made.Before(cached.made.Add(min(homeStartCache, c.homes.RenewAfter()/2))) {
		// ONLY WHILE WHAT IT WAS MADE ON STILL HOLDS; otherwise it is made again below.
		if err := c.homes.Current(ctx, cached.home); err == nil {
			home := cached.home

			return &nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryHome, Home: &home}, cached.made, true, nil
		}

		delete(c.startHomes, cmp.ID)
	}

	// A START WHOSE HOME FAILED WAITS ITS TURN, so two that stall cannot spend every pass's
	// allowance before the starts behind them.
	if until, ok := c.startHomeRetry[cmp.ID]; ok && made.Before(until.at) {
		return nil, time.Time{}, false, nil
	}

	// A PASS THAT HAS WAITED ITS WHOLE ALLOWANCE ON STARTS' HOMES MAKES NO MORE: this start
	// waits for the next pass, and the renewals after it run on time.
	if c.homeStartSpent >= homeStartBudget {
		return nil, time.Time{}, false, nil
	}

	makeCtx, cancel := context.WithTimeout(ctx, min(homeMakeBound, homeStartBudget-c.homeStartSpent))
	defer cancel()

	began := time.Now()
	home, err := c.homes.Home(makeCtx, ws, cmp)
	c.homeStartSpent += time.Since(began)

	switch {
	case errors.Is(err, ErrHomeRefused):
		// BACKED OFF TOO: a refused resume waits rather than end, and is asked again only
		// after the wait.
		c.backOffStartHome(cmp.ID)

		return nil, time.Time{}, false, err
	case err != nil:
		c.log.Warn("a workspace's home could not be made, so its start waits", "workspace", ws.ID,
			"compute", cmp.ID, "error", err)

		c.backOffStartHome(cmp.ID)

		return nil, time.Time{}, false, nil
	}

	delete(c.startHomeRetry, cmp.ID)

	if c.homes.RenewAfter() > 0 {
		c.startHomes[cmp.ID] = startHomeMade{home: home, made: made}
	}

	return &nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryHome, Home: &home}, made, true, nil
}

// backOffStartHome waits a start whose home failed before it is made again: homeRetry,
// doubled for each failure in a row, up to homeRetryMax.
func (c *Controller) backOffStartHome(compute string) {
	retry := c.startHomeRetry[compute]
	retry.failures++
	retry.at = c.now().Add(min(homeRetry<<min(retry.failures-1, 4), homeRetryMax))
	c.startHomeRetry[compute] = retry
}

// startRetry is when a start whose home failed is asked again, and how many failed in a
// row.
type startRetry struct {
	at       time.Time
	failures int
}

// startHomeMade is a home made for a compute's start, kept until the start is answered.
type startHomeMade struct {
	home nodeapi.HomeDelivery
	made time.Time
}

func (startHomeMade) String() string   { return "workspacectl.startHomeMade{[redacted]}" }
func (startHomeMade) GoString() string { return "workspacectl.startHomeMade{[redacted]}" }

func (startHomeMade) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, "workspacectl.startHomeMade{[redacted]}"); err != nil {
		return
	}
}

func (startHomeMade) LogValue() slog.Value {
	return slog.StringValue("workspacectl.startHomeMade{[redacted]}")
}

// startedWithHome records that a start carrying deliveries, its home made at made, was
// answered OK by the process incarnation: its home is attached, and renewed from when it
// was made.
func (c *Controller) startedWithHome(cmp workspace.Compute, deliveries nodeapi.WorkspaceDeliveries, made time.Time,
	incarnation string,
) {
	delete(c.startHomes, cmp.ID)

	// A HOME THAT NEVER LAPSES IS NEVER RENEWED, so nothing is kept of it.
	if !deliveries.Has(nodeapi.DeliveryHome) || c.homes == nil || c.homes.RenewAfter() <= 0 {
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
	if c.homes == nil {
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

	// A START'S HOME IS KEPT ONLY WHILE IT MAY STILL BE SENT: a compute that ended, or a home
	// past the time it is sent again, is forgotten, its credential with it.
	for id, made := range c.startHomes {
		if !ids[id] || !c.now().Before(made.made.Add(homeStartCache)) {
			delete(c.startHomes, id)
		}
	}

	for id := range c.startHomeRetry {
		if !ids[id] {
			delete(c.startHomeRetry, id)
		}
	}

	// A HOME THAT NEVER LAPSES IS NEVER RENEWED; what is kept of the starts above is pruned
	// whatever the backend.
	if len(running) == 0 || c.homes.RenewAfter() <= 0 {
		return nil
	}

	var errs []error

	first := c.homesNext % len(running)

	for i := range running {
		// ONE ALLOWANCE A PASS, shared by both of its sweeps, and each call bounded by what
		// is left of it.
		left := homeRenewBudget - c.homeRenewSpent
		if left <= 0 {
			c.homesNext = (first + i) % len(running)

			break
		}

		cmp := running[(first+i)%len(running)]
		began := time.Now()
		bounded, cancel := context.WithTimeout(ctx, left)
		err := c.renewHome(bounded, cmp)

		cancel()

		c.homeRenewSpent += time.Since(began)

		if err != nil {
			errs = append(errs, fmt.Errorf("compute %s: %w", cmp.ID, err))
		}
	}

	return errors.Join(errs...)
}

// renewHome is renewHomes for one running workspace compute.
func (c *Controller) renewHome(ctx context.Context, cmp workspace.Compute) error {
	// WHAT IS IN MEMORY FIRST, so a pass reads the ledger only for a home that is due.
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
	case st != nil && st.failedIncarnation == target.Incarnation && now.Before(st.retryAt):
		// A BACKOFF IS THE PROCESS'S IT WAS ASKED OF: one registered since holds nothing.
		return nil
	case st != nil && st.incarnation == target.Incarnation && now.Before(st.deliveredAt.Add(c.homes.RenewAfter())):
		return nil
	}

	ws, err := c.alloc.Workspace(ctx, cmp.WorkspaceID)
	if err != nil {
		return err
	}

	// ONLY A RUNNING WORKSPACE'S CURRENT VMM, and one not about to stop: a starting one is
	// given its home by its start, and one about to stop is given nothing new.
	if ws.CurrentCompute != cmp.ID || ws.State != workspace.StateRunning || aboutToStop(ws) {
		return nil
	}

	makeCtx, cancel := context.WithTimeout(ctx, homeMakeBound)
	home, err := c.homes.Home(makeCtx, ws, cmp)

	cancel()

	deliveries := nodeapi.WorkspaceDeliveries{{Kind: nodeapi.DeliveryHome, Home: &home}}

	if err != nil {
		c.homeFailed(cmp.ID, target.Incarnation)

		return fmt.Errorf("make the home again: %w", err)
	}

	// STILL ITS CURRENT, RUNNING VMM NOW THE CREDENTIAL IS MADE: one asked to stop while it
	// was being made is handed nothing.
	if ws, err = c.alloc.Workspace(ctx, cmp.WorkspaceID); err != nil {
		return err
	}

	if ws.CurrentCompute != cmp.ID || ws.State != workspace.StateRunning || aboutToStop(ws) {
		return nil
	}

	deliverCtx, cancelDeliver := context.WithTimeout(ctx, homeDeliverBound)
	defer cancelDeliver()

	// TO THE PROCESS IT WAS MADE FOR: a replacement registered since is asked on the next
	// pass, by its own registration.
	res, _, err := c.Ask(deliverCtx, cmp.Node, nodeapi.CommandWorkspaceDeliver, nodeapi.WorkspaceCommand{
		Compute: cmp.ID, Provider: cmp.Provider, Workspace: ws.ID, Repository: ws.Repository,
		Deliveries: deliveries,
	}, nodeplane.WorkspaceDispatch{Incarnation: target.Incarnation, Provider: cmp.Provider,
		MinWire: nodeapi.VersionHomes})

	switch {
	case err != nil:
		c.homeFailed(cmp.ID, target.Incarnation)

		return fmt.Errorf("deliver the home again: %w", err)
	case !res.OK:
		c.homeFailed(cmp.ID, target.Incarnation)

		// THE NODE'S WORDS ARE NOT QUOTED: they could carry the credential it holds now,
		// which this process no longer has to scrub them of. Its own log says why.
		return errors.New("deliver the home again: the node refused it")
	}

	c.homesState[cmp.ID] = &computeHome{deliveredAt: now, incarnation: target.Incarnation}

	return nil
}

// homeFailed keeps what was known of a compute's home and asks the process incarnation
// again after homeRetry, doubled for each failure in a row, up to homeRetryMax, counted
// from when the failure was known.
func (c *Controller) homeFailed(compute, incarnation string) {
	st := c.homesState[compute]
	if st == nil {
		st = &computeHome{}
		c.homesState[compute] = st
	}

	wait := homeRetry << min(st.failures, 4)
	st.failures++
	st.failedIncarnation = incarnation
	st.retryAt = c.now().Add(min(wait, homeRetryMax))
}

// aboutToStop says ws's VMM is asked to stop, as its repository tokens are judged: a
// suspend, or a destroy. NOT A REMOVAL ITS OWNER ASKED WITHOUT DISCARD (#1039), which its
// checkout may refuse when it is carried out, the workspace running on: until it is
// begun, its home is renewed as any running workspace's, so its credential never lapses
// under a workspace that keeps running.
func aboutToStop(ws workspace.Workspace) bool {
	return ws.Request == workspace.RequestSuspend || (ws.Request == workspace.RequestDestroy && !ws.RequestGuarded)
}

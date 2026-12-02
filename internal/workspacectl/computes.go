package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

// Computes carries a compute lease to a host and back: the one start, stop and
// presence a workspace's VMM, a golden's builder and a browser session's VMM (#1022)
// are each carried through, recording in the ledger only what a node's answer proves.
// The workspace controller holds one, and the browser session controller another, each
// for the computes it carries.
type Computes struct {
	ledger *alloc.Allocator
	wire   Wire
	log    *slog.Logger
	now    func() time.Time

	// findEvery is how often a running compute's host is asked whether its instance
	// exists, and absenceGrace how far apart two absences must be to prove it gone.
	// absentSince and lastFind are this process's observations, kept only in memory:
	// a restarted controller starts each run again, which delays a proof and never
	// makes one.
	findEvery    time.Duration
	absenceGrace time.Duration
	// mu guards the observations, which a controller carrying several hosts' computes at
	// once reads and writes from each; it is never held across a command.
	mu          sync.Mutex
	absentSince map[string]time.Time
	lastFind    map[string]time.Time

	// homesBackend is the backend a workspace's home lives on, "" for none (#513): a
	// workspace's destroy names its home on it, so its node lets go of the compute's key.
	homesBackend string
}

// NewComputes carries computes over wire, recording in a, asking a running compute's
// host whether its instance exists every findEvery and taking two absences grace apart
// as proof it is gone.
func NewComputes(a *alloc.Allocator, wire Wire, log *slog.Logger, now func() time.Time, findEvery,
	grace time.Duration,
) (*Computes, error) {
	if a == nil || wire == nil {
		return nil, errors.New("workspacectl: computes are carried over the ledger and the node wire")
	}

	if log == nil {
		log = slog.Default()
	}

	if now == nil {
		now = time.Now
	}

	return &Computes{ledger: a, wire: wire, log: log, now: now, findEvery: findEvery, absenceGrace: grace,
		absentSince: map[string]time.Time{}, lastFind: map[string]time.Time{}}, nil
}

// homeOf is the home a workspace's VMMs were started with, nil for an owner GitHub's ids
// were never recorded for, who has none.
func (c *Computes) homeOf(ctx context.Context, workspaceID string) (*nodeapi.HomeDelivery, error) {
	ws, err := c.ledger.Workspace(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("workspacectl: read workspace %s's owner, whose home its destroy names: %w",
			workspaceID, err)
	}

	return homeDelivery(c.homesBackend, ws), nil
}

// homeDelivery is ws's owner's home on backend, nil with none: no backend, or an owner
// GitHub's ids were never recorded for.
func homeDelivery(backend string, ws workspace.Workspace) *nodeapi.HomeDelivery {
	if backend == "" || ws.OwnerID <= 0 || ws.OrganisationID <= 0 {
		return nil
	}

	return &nodeapi.HomeDelivery{Backend: backend,
		Owner: nodeapi.HomeOwner{Org: ws.OrganisationID, User: ws.OwnerID}}
}

// GoldenEvidence is a golden's ledger record as a restore carries it back to its node.
func GoldenEvidence(g workspace.Golden) *nodeapi.SnapshotEvidence { return goldenEvidence(g) }

// ResultErr is a command's failure as an error, nil for one that succeeded.
func ResultErr(res nodeapi.CommandResult, err error) error { return resultErr(res, err) }

// ForgetAbsence drops this process's observations of one compute, so a run of absences
// starts again.
func (c *Computes) ForgetAbsence(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	delete(c.absentSince, id)
}

// Ask sends one command to a compute's host, fenced to the backend placement chose
// and, when given, to one node process.
func (c *Computes) Ask(ctx context.Context, node string, kind nodeapi.CommandKind, body nodeapi.WorkspaceCommand,
	fence nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	res, incarnation, err := c.wire.WorkspaceCommand(ctx, node, kind, body, fence)
	if err != nil {
		return res, incarnation, fmt.Errorf("%s on %s: %w", kind, node, err)
	}

	if res.Workspace == nil {
		res.Workspace = &nodeapi.WorkspaceResult{}
	}

	return res, incarnation, nil
}

// Launch asks a compute's host to start it, recording the process that takes the
// command before it is sent, and records what the answer proves: running, refused
// only when it proved nothing started, and otherwise nothing, so the next pass asks
// again and an ambiguous start stays charged.
func (c *Computes) Launch(ctx context.Context, cmp workspace.Compute, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand,
) (bool, error) {
	_, started, err := c.Start(ctx, cmp, kind, body)

	return started, err
}

// Start is Launch, answering also what the node said of a start it proved: a browser
// session's start carries what its engine verified.
func (c *Computes) Start(ctx context.Context, cmp workspace.Compute, kind nodeapi.CommandKind,
	body nodeapi.WorkspaceCommand,
) (*nodeapi.WorkspaceResult, bool, error) {
	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok {
		return nil, false, nil
	}

	epoch, err := c.ledger.MarkComputeLaunching(ctx, cmp.ID, cmp.Epoch, target.Incarnation)
	if err != nil {
		return nil, false, err
	}

	body.Compute, body.Provider = cmp.ID, cmp.Provider

	res, _, err := c.Ask(ctx, cmp.Node, kind, body, nodeplane.WorkspaceDispatch{
		Incarnation: target.Incarnation, Provider: cmp.Provider,
	})
	if err != nil {
		return nil, false, err
	}

	// WHAT THE NODE SAID IS LOGGED AND RECORDED BELOW, and never with a token the start
	// carried in it.
	res.Error = scrubbed(res.Error, body.Deliveries)

	switch {
	case res.OK:
		// RECORDED THOUGH THE PASS WAS CANCELLED: the node took the start, and whatever it
		// carried is in its guest; only the claim and the compute's epoch fence the write.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
		defer cancel()

		if _, err := c.ledger.MarkComputeRunning(recordCtx, cmp.ID, epoch); err != nil {
			return nil, false, err
		}

		return res.Workspace, true, nil
	case res.Workspace.NotAttempted:
		// NOTHING ACTED ON THIS ATTEMPT, so the start is asked again on a later pass,
		// the compute charged throughout. It goes back to placed only when this was its
		// first attempt: a compute already launching may have been started by an
		// earlier attempt whose answer was lost, and placed would let a destroy release
		// it unasked and a golden build lose the process its evidence must come from.
		c.log.Info("a start was not attempted; it is asked again", "compute", cmp.ID, "node", cmp.Node,
			"reason", res.Error)

		if cmp.Phase != workspace.PhasePlaced {
			return nil, false, nil
		}

		// RECORDED THOUGH THE PASS WAS CANCELLED: a stop that cancels a queued start is
		// when the plane proves it undelivered, and a placed compute left launching
		// would read after a restart as one that may have begun. The compute's epoch
		// and the controller's claim still fence the write.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
		defer cancel()

		return nil, false, c.ledger.MarkComputeUnattempted(recordCtx, cmp.ID, epoch)
	case res.Workspace.Stopped:
		// NO VMM, AND A CHECKOUT THAT MAY HOLD A GUEST'S WRITES (#976): a start whose
		// answer was lost after its guest ran, and whose VMM then ended. The compute is
		// gone on the node's proof, and the workspace goes to recovery, its checkout
		// kept, rather than destroyed as one that never ran.
		c.log.Warn("a start left no VMM and a checkout that may hold a guest's writes; the workspace needs "+
			"recovery", "compute", cmp.ID, "node", cmp.Node, "reason", res.Error)

		return nil, false, c.ledger.MarkComputeGone(ctx, cmp.ID, epoch, workspace.ProofTeardownStopped, "")
	case res.Workspace.NothingStarted:
		// A HOST THAT NO LONGER HOLDS THE GOLDEN is recorded so, in the transaction that
		// refuses the start, so that no later create of an unshared golden is placed
		// where its restore cannot start and no refusal waits on a fetch that cannot be.
		goldenAbsent := res.Workspace.Absent && kind != nodeapi.CommandGoldenBuild

		return nil, false, c.ledger.MarkComputeRefused(ctx, cmp.ID, epoch, "the node proved nothing started: "+res.Error,
			goldenAbsent)
	default:
		return nil, false, fmt.Errorf("%s of %s on %s did not answer whether anything started: %s",
			kind, cmp.ID, cmp.Node, res.Error)
	}
}

// Stop asks a compute's host to stop it, and releases its charge only on the host's
// proof it is gone.
func (c *Computes) Stop(ctx context.Context, cmp workspace.Compute) error {
	if cmp.Phase == workspace.PhasePlaced {
		// NEVER ASKED OF ANY HOST, so nothing can have started for it.
		return c.ledger.MarkComputeRefused(ctx, cmp.ID, cmp.Epoch, "stopped before any host was asked to start it", false)
	}

	epoch, err := c.ledger.MarkComputeStopping(ctx, cmp.ID, cmp.Epoch)
	if err != nil {
		return err
	}

	if _, ok := c.wire.WorkspaceTargetOf(cmp.Node); !ok {
		return nil
	}

	// A WORKSPACE'S VMM IS TORN DOWN ONLY BY A PROCESS THAT LETS GO OF ITS CHECKOUT, AND
	// WHOSE "GONE" IS A PROOF: an older one, a host downgraded under it, would stop the
	// VMM, answer stopped and leave the checkout mapped, or answer absent a VMM under a
	// chroot base it no longer searches (#1085), so the stop waits, charged, until the
	// host speaks the store's wire.
	dispatch := nodeplane.WorkspaceDispatch{}

	switch cmp.Kind {
	case workspace.KindWorkspace:
		dispatch.MinWire = nodeapi.VersionWorkspaceStore
	case workspace.KindBrowserSession:
		// A BROWSER SESSION'S VMM BY A PROCESS THAT KNOWS ONE (#1022), whose destroy holds
		// the instance to the session its restore recorded.
		dispatch.MinWire = nodeapi.VersionBrowserSessions
	}

	body := nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider}

	// A WORKSPACE'S HOME IS LET GO OF WITH ITS VMM (#513): the destroy names it, and the
	// node revokes the key it made this compute once the VMM is proved gone, answering
	// stopped only then. Only a VMM whose owner GitHub's ids name was ever given one.
	if cmp.Kind == workspace.KindWorkspace && c.homesBackend != "" {
		home, err := c.homeOf(ctx, cmp.WorkspaceID)
		if err != nil {
			return err
		}

		body.Home = home
	}

	res, _, err := c.Ask(ctx, cmp.Node, nodeapi.CommandWorkspaceDestroy, body, dispatch)
	if err != nil {
		return err
	}

	if !res.OK {
		return fmt.Errorf("stop %s on %s: %s", cmp.ID, cmp.Node, res.Error)
	}

	if !res.Workspace.Stopped {
		// REQUESTED IS NOT STOPPED: the charge stays until a later answer proves it.
		return nil
	}

	return c.ledger.MarkComputeGone(ctx, cmp.ID, epoch, workspace.ProofTeardownStopped, "")
}

// Presence asks a running compute's host whether its instance still exists, and
// records the compute gone when the host has positively found none twice, the two
// answers at least the absence grace apart: a host that rebooted under a workspace.
// It touches nothing on the host. An answer that is not a positive finding (an
// error, a host not registered) starts the run again, because "could not tell" is
// not "absent".
func (c *Computes) Presence(ctx context.Context, cmp workspace.Compute) (bool, error) {
	now := c.now()

	c.mu.Lock()
	last, asked := c.lastFind[cmp.ID]
	c.mu.Unlock()

	if asked && now.Sub(last) < c.findEvery {
		return false, nil
	}

	if _, ok := c.wire.WorkspaceTargetOf(cmp.Node); !ok {
		c.ForgetAbsence(cmp.ID)

		return false, nil
	}

	c.mu.Lock()
	c.lastFind[cmp.ID] = now
	c.mu.Unlock()

	// THE GRACE RUNS FROM THE FIRST ABSENCE'S RECEIPT TO THE CONFIRMING ASK'S
	// DISPATCH (now), so a slow first answer cannot fill it: the two observations are
	// at least the grace apart in what the host saw.
	res, _, err := c.wire.WorkspaceCommand(ctx, cmp.Node, nodeapi.CommandWorkspaceFind,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider}, nodeplane.WorkspaceDispatch{})
	received := c.now()

	switch {
	case err != nil || !res.OK:
		c.ForgetAbsence(cmp.ID)

		return false, resultErr(res, err)
	case res.Workspace == nil:
		// AN ANSWER THAT CARRIES NO OBSERVATION IS NO ABSENCE: only the node's own finding
		// of nothing is one, and a run of absences starts again.
		c.ForgetAbsence(cmp.ID)

		return false, fmt.Errorf("%s answered a find of %s with no observation", cmp.Node, cmp.ID)
	}

	if res.Workspace.Found {
		c.ForgetAbsence(cmp.ID)

		return false, nil
	}

	c.mu.Lock()
	first, seen := c.absentSince[cmp.ID]
	if !seen {
		c.absentSince[cmp.ID] = received
	}
	c.mu.Unlock()

	if !seen || now.Sub(first) < c.absenceGrace {
		return false, nil
	}

	c.log.Warn("a running compute's host has found no instance for it twice, across the grace; it is "+
		"recorded gone", "compute", cmp.ID, "node", cmp.Node, "kind", cmp.Kind, "absent_since", first)

	c.mu.Lock()
	delete(c.absentSince, cmp.ID)
	delete(c.lastFind, cmp.ID)
	c.mu.Unlock()

	return true, c.ledger.MarkComputeGone(ctx, cmp.ID, cmp.Epoch, workspace.ProofInventoryAbsent, "")
}

// Forget drops what this process observed of computes that are no
// longer open, so a later run of absences never pairs with an earlier one.
func (c *Computes) Forget(open map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, m := range []map[string]time.Time{c.absentSince, c.lastFind} {
		for id := range m {
			if !open[id] {
				delete(m, id)
			}
		}
	}
}

// EnsureGolden makes sure a host holds a golden before a restore of it is asked
// there: published where it was captured, fetched elsewhere on the same store.
func (c *Computes) EnsureGolden(ctx context.Context, node string, g workspace.Golden) (bool, error) {
	copies, err := c.ledger.GoldenCopies(ctx, g.ID)
	if err != nil {
		return false, err
	}

	if copies[node] == workspace.CopyPresent {
		return true, nil
	}

	if _, ok := c.wire.WorkspaceTargetOf(node); !ok {
		return false, nil
	}

	res, _, err := c.Ask(ctx, node, nodeapi.CommandGoldenFetch, nodeapi.WorkspaceCommand{
		Snapshot: g.Snapshot, Golden: goldenEvidence(g),
	}, nodeplane.WorkspaceDispatch{})
	if err != nil {
		return false, err
	}

	if !res.OK {
		return false, fmt.Errorf("fetch golden %s to %s: %s", g.ID, node, res.Error)
	}

	return true, c.ledger.MarkGoldenCopy(ctx, g.ID, node, workspace.CopyPresent)
}

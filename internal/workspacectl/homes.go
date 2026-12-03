package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/junioryono/billet/internal/alloc"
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

// HomeRevoker is a Homes whose keys stay valid until the control plane revokes them: a
// cephfs home's, a key per compute that the control plane authorized (#1157). Each
// compute's key is recorded owed in the ledger before it is made (alloc.RecordComputeHome),
// and revoked by the control plane once its compute is proved gone (#1214), whatever its
// node did or could not do: no node is relied on to revoke.
type HomeRevoker interface {
	// Where is where a key made now would be given, as its obligation is recorded; an
	// error is could-not-tell, on which nothing is made.
	Where(ctx context.Context) (string, error)
	// Given is where the home Home made was given, in Where's terms.
	Given(home nodeapi.HomeDelivery) (string, error)
	// Entity is the name the key compute mounts owner's home with is authorized under,
	// recorded with its obligation so a revocation proves that name absent and no other.
	Entity(owner nodeapi.HomeOwner, compute string) string
	// Revoke ends compute's key to owner's home, named entity, at place: nil only on proof
	// the key is gone there. A place this control plane does not reach now, or a name it
	// would not give that key now, is an error, and the key stays owed.
	Revoke(ctx context.Context, owner nodeapi.HomeOwner, compute, place, entity string) error
}

// ErrHomeRefused is a workspace that can never be given its home as things stand.
var ErrHomeRefused = errors.New("workspacectl: the workspace cannot be given its owner's home")

// WithHomes gives every workspace's start its owner's home. Without it no workspace is
// given one.
func WithHomes(h Homes) Option { return func(c *Controller) { c.homes = h } }

// recordHome records on workspace id what became of its owner's home when cmp's VMM was
// proved stopped or suspended (#1316): cleared on its guest's word that it settled; its
// node's reason, held to the closed set, when it did not; and with no answer, too old below
// VersionHomeSettle or unanswered at it, when a home was owed (named, or the workspace's own
// record keeps its conversation in one), nothing otherwise. Its write's error is returned,
// so the caller holds the stop's proof for a later pass rather than release the compute
// beside a record that does not say what became of the home.
func (c *Computes) recordHome(ctx context.Context, id string, cmp workspace.Compute, home *nodeapi.HomeDelivery,
	wire int, res *nodeapi.WorkspaceResult,
) error {
	if cmp.Kind != workspace.KindWorkspace || id == "" || res == nil {
		return nil
	}

	// AN ANSWER IS RECORDED THOUGH NO HOME WAS NAMED: the node settles from its own record of
	// one, which a deployment that no longer names homes still holds.
	answered := wire >= nodeapi.VersionHomeSettle && (res.HomeSettled || res.HomeUnsettled != "")

	var why string

	switch {
	case answered && res.HomeSettled:
		why = ""
	case answered:
		why = res.HomeUnsettled
		if !nodeapi.HomeUnsettledReasons[why] {
			why = nodeapi.HomeUnanswered
		}
	default:
		// NO ANSWER OF A HOME: whether one was owed is the home named, or the workspace's own
		// record of the home its conversation is kept in, never this configuration or this
		// wire, which can change between a launch and its stop.
		if home == nil {
			owed, err := c.homeOwed(ctx, id)
			if err != nil || !owed {
				return err
			}
		}

		why = nodeapi.HomeUnanswered
		if wire < nodeapi.VersionHomeSettle {
			why = nodeapi.HomeTooOld
		}
	}

	if why != "" {
		c.log.Warn("a workspace's VMM was stopped without its guest settling its owner's home; what the home holds of "+
			"its last writes is could-not-tell", "workspace", id, "compute", cmp.ID, "node", cmp.Node, "reason", why)
	}

	return c.ledger.SetHomeUnsettled(ctx, id, why)
}

// homeOwed is whether workspace id keeps its conversation in its owner's home, by its own
// record: a workspace no longer there owes nothing.
func (c *Computes) homeOwed(ctx context.Context, id string) (bool, error) {
	ws, err := c.ledger.Workspace(ctx, id)
	if errors.Is(err, alloc.ErrWorkspaceNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}

	// A RESUME'S HOME TOO: a launch whose answer was lost writes it without proving it kept.
	return ws.ConversationHome != "" || ws.ResumeHome != "", nil
}

// endedUnsettled records the home of cmp's workspace unanswered before cmp is proved gone
// by its VMM's own end (#1316): nothing settled it.
func (c *Computes) endedUnsettled(ctx context.Context, cmp workspace.Compute) error {
	if cmp.Kind != workspace.KindWorkspace || cmp.WorkspaceID == "" {
		return nil
	}

	if c.homes == nil {
		owed, err := c.homeOwed(ctx, cmp.WorkspaceID)
		if err != nil || !owed {
			return err
		}
	}

	return c.ledger.SetHomeUnsettled(ctx, cmp.WorkspaceID, nodeapi.HomeUnanswered)
}

// homeUnanswered records workspace id's home pending before a stop of cmp that names it is
// asked (#1316), so an answer lost after the VMM stopped leaves could-not-tell, never what
// was recorded before: what the node answers replaces it.
func (c *Computes) homeUnanswered(ctx context.Context, id string, cmp workspace.Compute, home *nodeapi.HomeDelivery) {
	if cmp.Kind != workspace.KindWorkspace || home == nil || id == "" {
		return
	}

	c.setHome(ctx, id, cmp, nodeapi.HomePending)
}

// keepHome puts back what workspace ws's home held recorded before a removal that stopped
// nothing, which homeUnanswered replaced while it was asked: never the placeholder itself,
// which a removal asked before and not answered left, since nothing stopped then either.
func (c *Computes) keepHome(ctx context.Context, ws workspace.Workspace) {
	kept := ws.HomeUnsettled
	if kept == nodeapi.HomePending {
		kept = ""
	}

	c.setHome(ctx, ws.ID, workspace.Compute{}, kept)
}

// setHome writes why for workspace id, logging a write that fails: it holds no proof of a
// stop, and nothing asked again could record it later.
func (c *Computes) setHome(ctx context.Context, id string, cmp workspace.Compute, why string) {
	if err := c.ledger.SetHomeUnsettled(ctx, id, why); err != nil {
		c.log.Warn("what became of a workspace's home at its stop could not be recorded", "workspace", id,
			"compute", cmp.ID, "reason", why, "error", err)
	}
}

// namedHome is the home a destroy of cmp names, nil for none: only a workspace's VMM on a
// deployment with homes, to a process at the homes' wire. A HINT: the node lets go of what
// its own record says it attached, whatever the destroy names, so a destroy is never held
// for it, nor for its node's homes (#1215). NO NODE IS RELIED ON TO REVOKE: a cephfs key
// is the control plane's to revoke once the compute is proved gone (revokeHomes), and an
// EFS credential lives only in the memory of the process that attached it and lapses
// within its hour.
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

	// NOR A KEY THE CONTROL PLANE REVOKES TO A PROCESS BELOW THE WIRE THAT CARRIES IT
	// (VersionPlaneHomes, #1157): the start could never be sent there, and the key made for it
	// would wait owed on a compute that may run for weeks.
	if _, revokes := c.homes.(HomeRevoker); revokes && target.Wire < nodeapi.VersionPlaneHomes {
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
	home, err := c.makeStartHome(makeCtx, ws, cmp)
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

// errHomeElsewhere is a key made somewhere other than its obligation was recorded: owed
// there too, and never delivered.
var errHomeElsewhere = errors.New("workspacectl: the home's key was given somewhere other than its record says")

// makeStartHome is the home a start of ws's compute carries. A home whose key the control
// plane revokes (HomeRevoker) is recorded owed in the ledger first, where it would be
// given, so no key exists that no row names; one given anywhere else is recorded owed
// there too, and is could-not-tell, delivered to no guest.
func (c *Controller) makeStartHome(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute) (
	nodeapi.HomeDelivery, error,
) {
	r, revokes := c.homes.(HomeRevoker)
	if !revokes {
		return c.homes.Home(ctx, ws, cmp)
	}

	// BY GITHUB'S IDS ONLY, as Home holds it: an owner the ledger has none for has no home,
	// and no key is recorded for one.
	if ws.OrganisationID <= 0 || ws.OwnerID <= 0 {
		return nodeapi.HomeDelivery{}, fmt.Errorf("%w: its owner was not recorded by GitHub's ids, and a home is "+
			"kept by them", ErrHomeRefused)
	}

	place, err := r.Where(ctx)
	if err != nil {
		return nodeapi.HomeDelivery{}, fmt.Errorf("where the home's key would be given could not be told: %w", err)
	}

	owner := nodeapi.HomeOwner{Org: ws.OrganisationID, User: ws.OwnerID}
	entity := r.Entity(owner, cmp.ID)

	// THE OBLIGATION BEFORE THE KEY: a record that fails makes no key.
	if err := c.alloc.RecordComputeHome(ctx, cmp.ID, place, entity, ws.OrganisationID, ws.OwnerID); err != nil {
		return nodeapi.HomeDelivery{}, fmt.Errorf("record the home's key owed its revocation: %w", err)
	}

	home, err := c.homes.Home(ctx, ws, cmp)
	if err != nil {
		return nodeapi.HomeDelivery{}, err
	}

	// WHERE THE KEY WAS GIVEN, by what the home says and by the store's answer after: a
	// store that moved while the key was made may have given it elsewhere, which is
	// recorded owed there and delivered nowhere.
	given, givenErr := r.Given(home)
	if givenErr == nil && given != place {
		// RECORDED THOUGH THE PASS WAS CANCELLED: the key exists there now.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
		defer cancel()

		if err := c.alloc.RecordComputeHome(recordCtx, cmp.ID, given, entity, ws.OrganisationID, ws.OwnerID); err != nil {
			return nodeapi.HomeDelivery{}, errors.Join(fmt.Errorf("%w: at %s, and it was recorded at %s",
				errHomeElsewhere, given, place), err)
		}

		return nodeapi.HomeDelivery{}, fmt.Errorf("%w: at %s, and it was recorded at %s; it is owed its revocation "+
			"at both", errHomeElsewhere, given, place)
	}

	after, afterErr := r.Where(ctx)

	switch {
	case home.Ceph == nil || home.Ceph.Entity != entity:
		// UNDER THE NAME RECORDED OR DELIVERED NOWHERE: a key made under another name is one
		// no row would revoke by its name. Defence in depth: the store derives the name it
		// authorizes as Entity does, so this answers only a store that broke that rule, whose
		// key is then left to an operator (docs/operating/credential-homes.md).
		return nodeapi.HomeDelivery{}, fmt.Errorf("%w: the key was made under a name its record does not give",
			errHomeElsewhere)
	case givenErr != nil:
		return nodeapi.HomeDelivery{}, fmt.Errorf("where the home's key was given could not be told: %w", givenErr)
	case afterErr != nil || after != place:
		return nodeapi.HomeDelivery{}, fmt.Errorf("%w: its store changed or could not be told while it was made",
			errors.Join(errHomeElsewhere, afterErr))
	}

	return home, nil
}

const (
	// homeRevokeBudget bounds the revocations one pass makes, by the wall clock; what is
	// left is taken first on the next.
	homeRevokeBudget = time.Minute
	// homeRevokeBound bounds one revocation, and the pass's one question of where the homes
	// are.
	homeRevokeBound = 30 * time.Second
	// homeRevokeFailures is how many revocations may fail in one pass before it asks no more:
	// a store whose monitors answer and whose volumes module does not would otherwise cost a
	// bound a row.
	homeRevokeFailures = 3
)

// revokeHomes revokes every home key owed its revocation whose compute is proved gone
// (#1214): a teardown's confirmation, two absences, an operator's assertion for a
// decommissioned host, a start that proved nothing began, or a suspend. ON THE COMPUTE'S PROOF ALONE,
// never a timer, and whatever its node did: a node lost, wiped or replaced by a build that
// revokes nothing leaves a key no one else would. A revocation that fails is asked again
// after a backoff; a place this control plane does not reach now holds the key owed.
func (c *Controller) revokeHomes(ctx context.Context) error {
	// THE ALLOWANCE COUNTS THE LEDGER'S READ TOO.
	listed := time.Now()

	owed, err := c.alloc.OwedClosedComputeHomes(ctx)

	c.homeRevokeSpent += time.Since(listed)

	if err != nil {
		return err
	}

	keys := make(map[string]bool, len(owed))
	for i := range owed {
		keys[owed[i].Compute+"\x00"+owed[i].Place] = true
	}

	for key := range c.homeRevokeRetry {
		if !keys[key] {
			delete(c.homeRevokeRetry, key)
		}
	}

	if len(owed) == 0 {
		return nil
	}

	r, ok := c.homes.(HomeRevoker)
	if !ok {
		// NOTHING HERE CAN REVOKE THEM: homes turned off, or another backend. Said every
		// pass, since each is a key that still works.
		return fmt.Errorf("%d home keys of computes proved gone are owed their revocation, and this control plane "+
			"provisions no cephfs home to revoke them with; set server.workspaces.homes.cephfs back, or revoke each "+
			"by hand (docs/operating/credential-homes.md)", len(owed))
	}

	// NOTHING MORE ONCE THE ALLOWANCE IS SPENT, the ledger's read included: the next pass asks.
	if c.homeRevokeSpent >= homeRevokeBudget {
		return fmt.Errorf("%d home keys of computes proved gone are owed their revocation, and this pass's "+
			"allowance was spent before any was asked", len(owed))
	}

	// WHERE THIS CONTROL PLANE'S HOMES ARE, asked once a pass: a store that cannot say asks
	// nothing more this pass, so an outage costs one bounded question rather than every
	// row's revocations, and a row given elsewhere is held without asking the store.
	whereCtx, cancelWhere := context.WithTimeout(ctx, min(homeRevokeBound, homeRevokeBudget-c.homeRevokeSpent))
	began := time.Now()
	here, err := r.Where(whereCtx)

	cancelWhere()

	c.homeRevokeSpent += time.Since(began)

	if err != nil {
		return fmt.Errorf("%d home keys of computes proved gone are owed their revocation, and where this control "+
			"plane's homes are could not be told, so none is revoked this pass: %w", len(owed), err)
	}

	var (
		errs     []error
		failures int
		held     int
	)

	// FROM WHERE THE LAST PASS STOPPED, by the row it stopped at rather than its index, so
	// keys that keep failing first in the list never hold the ones after them past every
	// pass's allowance, and rows revoked meanwhile shift no row past its turn. The list is in
	// the ledger's order: when it was recorded, its compute and its place.
	first := 0

	if next := c.homeRevokeNext; next != (revokeCursor{}) {
		for i := range owed {
			if h := &owed[i]; next.atOrBefore(revokeCursor{h.RecordedAt, h.Compute, h.Place}) {
				first = i

				break
			}
		}
	}

	c.homeRevokeNext = revokeCursor{}

	for i := range owed {
		at := (first + i) % len(owed)
		h := owed[at]
		key := h.Compute + "\x00" + h.Place

		if until, ok := c.homeRevokeRetry[key]; ok && c.now().Before(until.at) {
			continue
		}

		// GIVEN WHERE THIS CONTROL PLANE'S HOMES ARE NOT, OR UNDER A NAME IT WOULD NOT GIVE THE
		// KEY NOW: could-not-tell, held owed, and asked of no store.
		if h.Place != here || r.Entity(nodeapi.HomeOwner{Org: h.Org, User: h.User}, h.Compute) != h.Entity {
			held++

			continue
		}

		left := homeRevokeBudget - c.homeRevokeSpent
		if left <= 0 || failures >= homeRevokeFailures {
			c.homeRevokeNext = revokeCursor{h.RecordedAt, h.Compute, h.Place}

			break
		}

		// THE ALLOWANCE COUNTS THE LEDGER'S WRITE TOO, so a contended ledger cannot stretch a
		// pass past it behind fast revocations.
		began := time.Now()
		revokeCtx, cancel := context.WithTimeout(ctx, min(left, homeRevokeBound))
		err := r.Revoke(revokeCtx, nodeapi.HomeOwner{Org: h.Org, User: h.User}, h.Compute, h.Place, h.Entity)

		cancel()

		if err == nil {
			// RECORDED THOUGH THE PASS WAS CANCELLED: the key is gone, and asking again only
			// costs the store a wait.
			recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), unattemptedRecordBudget)
			err = c.alloc.MarkComputeHomeRevoked(recordCtx, h.Compute, h.Place)

			cancelRecord()
		}

		c.homeRevokeSpent += time.Since(began)

		if err != nil {
			retry := c.homeRevokeRetry[key]
			retry.failures++
			retry.at = c.now().Add(min(homeRetry<<min(retry.failures-1, 4), homeRetryMax))
			c.homeRevokeRetry[key] = retry

			errs = append(errs, fmt.Errorf("revoke compute %s's home key at %s: %w", h.Compute, h.Place, err))
			failures++

			continue
		}

		delete(c.homeRevokeRetry, key)
		c.log.Info("revoked the home key of a compute proved gone", "compute", h.Compute, "workspace", h.Workspace,
			"place", h.Place)
	}

	if held > 0 {
		errs = append(errs, fmt.Errorf("%d home keys of computes proved gone are owed their revocation at a place "+
			"other than %s, where this control plane's homes are now, or under a name it would not give them now, so "+
			"whether each is revoked cannot be told here (docs/operating/credential-homes.md)", held, here))
	}

	return errors.Join(errs...)
}

// revokeCursor is the owed key a pass's revocations stopped at, in the ledger's order.
type revokeCursor struct{ recordedAt, compute, place string }

// atOrBefore reports whether k sorts at or before o.
func (k revokeCursor) atOrBefore(o revokeCursor) bool {
	switch {
	case k.recordedAt != o.recordedAt:
		return k.recordedAt < o.recordedAt
	case k.compute != o.compute:
		return k.compute < o.compute
	default:
		return k.place <= o.place
	}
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
	// whatever the backend. NOR ONE WHOSE KEY THE CONTROL PLANE REVOKES (HomeRevoker): its key
	// is made only by a start, after its obligation is recorded (makeStartHome), and a renewal
	// would make one no row names.
	if _, revokes := c.homes.(HomeRevoker); revokes || len(running) == 0 || c.homes.RenewAfter() <= 0 {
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

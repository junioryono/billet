package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/dispatch"
)

// reconcilePool matches a tier to GitHub's authoritative assigned-job count.
// Growth creates anonymous physical members because individual job entries are
// lifecycle data and may be truncated. Only idle members are selected for
// shrinkage; a busy member belongs to a job regardless of what any aggregate
// says while messages are in flight.
func (l *Listener) reconcilePool(ctx context.Context, desired int) error {
	if l.messageHeld() {
		return nil
	}
	if l.beforePoolReconcile != nil {
		l.beforePoolReconcile()
	}
	if l.alloc == nil || desired < 0 {
		return nil
	}
	runners, err := l.alloc.PoolRunners(ctx, l.tier)
	if err != nil {
		l.order.keeps(l.tier, keptUnknown)

		return fmt.Errorf("server: read runner pool for %s reconciliation: %w", l.tier, err)
	}

	for i := range runners {
		if runners[i].Status == alloc.PoolRunnerRetiring && !l.launchInFlight(runners[i].LeaseID) &&
			!l.cleanupOwns(runners[i].LaunchRequestID) {
			l.retirePoolMember(ctx, runners[i])
		}
	}
	l.recheckReinstated(ctx, runners)

	// A RECONCILIATION THAT CANNOT READ ITS RUNNERS LEAVES THIS TIER'S DEBT UNKNOWN, which
	// no other tier's urgent assignment goes past, rather than what it last said.
	runners, err = l.alloc.PoolRunners(ctx, l.tier)
	if err != nil {
		l.order.keeps(l.tier, keptUnknown)

		return fmt.Errorf("server: refresh runner pool for %s reconciliation: %w", l.tier, err)
	}
	active, releases, err := l.alloc.ActiveRunnersAt(ctx, l.tier)
	if err != nil {
		l.order.keeps(l.tier, keptUnknown)

		return fmt.Errorf("server: count active runner leases for %s reconciliation: %w", l.tier, err)
	}

	// READ ONCE, so every purchase in this loop and the record below judge the
	// tier as it stood at one instant, unless targets are weighted (below).
	admission := l.admission(ctx)

	// WHAT THE TIER'S RUNNERS COVER OF ITS KEPT ASSIGNMENTS: those running a job or
	// being retired cover none, and every other runner one, so each purchase below
	// covers one more. A read that fails makes nothing urgent.
	l.loadKept(ctx)

	checked := l.clock()
	cover := keptCover{desired: desired}

	if read, err := l.alloc.KeptCover(ctx, l.tier); err != nil {
		l.log.Warn("could not count what covers this tier's kept assignments; none buys out of turn "+
			"until it is counted", "tier", l.tier, "error", err)
	} else {
		cover.known, cover.active, cover.claimed, cover.busy = true, read.Active, read.Claimed, read.Busy
	}

	// PUBLISHED AS READ, BEFORE ANY PURCHASE: another tier must not go past this one on
	// what it last said while this pass buys (Codex review, 2026-12-02). A pass a
	// purchase or a launch fails out of reads it again and publishes that.
	l.publishKept(cover)

	launched := false
	slotsTaken := false

	for active < desired {
		// BOUGHT ONE AT A TIME, LAUNCHED TOGETHER. Each purchase still asks the
		// order and the allocator on its own, exactly as before; what changes is
		// that up to poolLaunchBatch members bought in a row start at once rather
		// than each waiting for the last to boot. A tier launching one member at a
		// time started one runner every 30 to 65 seconds however much room was free
		// (2026-10-03, with 66 runners wanted on one tier).
		var batch []poolLaunch

		// ONLY WHAT MAY START NOW, WHEN A LAUNCH RUNS BESIDE THIS LOOP. The rest waits
		// for one to end, which wakes the loop (exchange), rather than sitting bought
		// behind them with its capacity charged and its command's clock running.
		room := max(l.poolLaunchBatch, 1)
		if l.backgroundLaunches {
			room = l.launchRoom()
			if room == 0 {
				slotsTaken = true

				break
			}
		}

		l.mu.Lock()
		l.batchBuying, l.batchBought = true, false
		l.mu.Unlock()

		for active < desired && len(batch) < room {
			lease, job, err := l.buyPoolMember(ctx, admission, cover)
			if err != nil {
				l.endBatchBuying()

				err = errors.Join(err, l.launchPool(ctx, batch))

				// WHAT THIS PASS BOUGHT BEFORE IT FAILED covers what it covers (Codex
				// review, 2026-12-02).
				l.refreshKept(ctx, cover, false)

				return err
			}
			if lease == nil {
				break
			}
			batch = append(batch, poolLaunch{lease: lease, job: job})
			active++
			cover.active++

			// A WEIGHTED ORDER IS JUDGED ON WHAT THE LAST PURCHASE HELD: a target
			// behind by one lease's worth would otherwise buy its whole backlog on
			// the rank it had when it was behind.
			if admission.TargetRank != nil {
				admission = l.admission(ctx)
			}
		}

		l.endBatchBuying()

		if len(batch) == 0 {
			break
		}
		if err := l.launchPool(ctx, batch); err != nil {
			l.refreshKept(ctx, cover, false)

			return err
		}

		launched = true

		if l.backgroundLaunches {
			break
		}
	}

	// COUNTED AGAIN AFTER A LAUNCH, which can fail and release its lease
	// without an error: the count above went up when the lease was bought, and
	// a demand published as met while its job waits is what a drain would read
	// as drained. A recount that cannot be read leaves the demand unknown.
	counted := true

	if launched {
		if recount, at, err := l.alloc.ActiveRunnersAt(ctx, l.tier); err == nil {
			active, releases = recount, at
		} else {
			counted = false

			l.log.Warn("could not count this tier's runners after launching; what it still wants "+
				"is reported unknown until the next reconciliation", "tier", l.tier, "error", err)
		}

		// AND WHAT COVERS THE KEPT ASSIGNMENTS, read again, or a launch that failed and
		// handed its lease back would be published as covering one (Codex review,
		// 2026-12-02).
		if read, err := l.alloc.KeptCover(ctx, l.tier); err == nil {
			cover.known, cover.active, cover.claimed, cover.busy = true, read.Active, read.Claimed, read.Busy
		} else {
			cover.known = false
		}
	}

	// WHAT THIS TIER STILL WANTS, recorded for the order. Demand that is met, or
	// that GitHub's count says has gone away, releases this tier's place rather
	// than holding the fleet behind work nobody is waiting for any more. DATED
	// BY GITHUB'S LAST WORD on the statistics it is counted from, not by when
	// this ran: a reconciliation reruns on cached statistics before every poll,
	// and an assignment made before a seal and not yet delivered would otherwise
	// be counted as none under a date after it (observedAt).
	l.mu.Lock()
	l.waitingFor, l.demandKnown, l.demandAt = max(desired-active, 0), counted, l.observedAt
	l.demandReleases = releases
	l.mu.Unlock()

	// THE ORDER LEARNS HOW LONG THIS TIER HAS OWED A RUNNER, and the next kept assignment
	// to turn urgent wakes this loop, which buys for it then.
	l.publishKept(cover)
	l.armKeptWake(cover, checked)

	// A TIER THAT COULD NOT GROW WHATEVER ANYONE FREED DOES NOT HOLD THE LINE.
	// Its refusal is its own cap, a pin on a host that is gone, or a shape no
	// live host fits, and none of those is cured by another tier's job ending;
	// recorded as the longest waiter it would stop the whole fleet buying room
	// that is free (#157).
	//
	// READ AGAIN, AFTER THE PURCHASES: what this tier could grow to is judged as
	// it stands now, not as it stood before it bought. The tier that reached its
	// own cap in the loop above could still grow when the loop began, and
	// recording that answer is exactly the outage this fixes.
	if active < desired {
		admission = l.admission(ctx)
	}

	switch {
	case active < desired && admission.CanGrow && slotsTaken:
		l.order.waitsOnLaunches(l.tier, admission)
	case active < desired && admission.CanGrow:
		l.order.waits(l.tier, admission)
		l.askForAHold(ctx, admission)
	default:
		l.order.served(l.tier)
	}

	if active >= desired {
		l.refusalServed()
	}

	surplus := active - desired
	if surplus <= 0 {
		l.retireOfflineMembers(ctx, runners)

		// A RUNNER RETIRED FOR BEING OFFLINE may have been one the count above
		// had covering an assigned job, and its retirement left the count
		// unknown (retirePoolMember); a count of none is the one it can make
		// wrong. Either is counted again.
		l.mu.Lock()
		invalidated := !l.demandKnown
		l.mu.Unlock()

		if invalidated || (surplus == 0 && desired > 0) {
			l.recountDemand(ctx, desired)
		}

		// AND WHAT COVERS ITS KEPT ASSIGNMENTS, whatever a retirement claimed or failed
		// to say it claimed: a retired runner covered one, which may now be uncovered,
		// owed and urgent (Codex review, 2026-12-02).
		l.refreshKept(ctx, cover, true)

		return nil
	}
	attempted := false

	for i := range runners {
		if surplus == 0 {
			break
		}
		if runners[i].Status != alloc.PoolRunnerIdle || l.launchInFlight(runners[i].LeaseID) ||
			l.cleanupOwns(runners[i].LaunchRequestID) {
			continue
		}
		// ATTEMPTED IS ENOUGH: a claim whose answer was lost may have been made.
		attempted = true

		if err := l.alloc.RetirePoolRunner(ctx, runners[i].LeaseID); err != nil {
			l.log.Error("could not claim an idle pool member for scale-down", "tier", l.tier,
				"runner", runners[i].RunnerName, "error", err)
			continue
		}
		runners[i].Status = alloc.PoolRunnerRetiring
		l.retirePoolMember(ctx, runners[i])
		surplus--
	}

	// A SURPLUS RUNNER RETIRED covered a kept assignment as idle, and may have been all
	// that did (Codex review, 2026-12-02).
	if attempted {
		l.refreshKept(ctx, cover, true)
	}

	return nil
}

// buyPoolMember buys and assigns the next pool member, or records why it bought none
// and returns no lease.
//
// WHOSE TURN IT IS, asked before the purchase and not after: under fair the room a
// finished job leaves belongs to the longest-waiting tier until its shape fits, and a
// tier that bought first would have taken it (admissionQueue).
//
// AND OUT OF TURN WHEN THAT TAKES NOTHING FROM THE WAITERS AHEAD: the allocator buys
// only while each of them could still be granted one lease of its own, in the
// purchase's transaction (#346).
//
// AND OUT OF TURN, TAKING WHAT IT MUST, FOR A KEPT ASSIGNMENT ABOUT TO BE LOST TO
// GITHUB'S PICKUP DEADLINE (#950), whenever the order is what refused it: the line, or
// the waiters a purchase must leave room for.
func (l *Listener) buyPoolMember(ctx context.Context, admission alloc.TierAdmission, cover keptCover,
) (*alloc.Lease, dispatch.Job, error) {
	var protect []string
	if !l.order.mayBuy(l.tier, admission) {
		protect = l.order.ahead(l.tier, admission)
		if len(protect) == 0 {
			var past []string
			if waiter, _, held := l.order.heldBy(l.tier, admission); held {
				past = []string{waiter}
			}

			return l.buyKeptOutOfTurn(ctx, cover, past, func() refusal { return l.orderRefusal(admission) })
		}
	}

	if err := l.backPoolSlotLeaving(ctx, protect); err != nil {
		return nil, dispatch.Job{}, err
	}

	lease, job, err := l.assignPoolSlot(ctx)
	if err != nil || lease != nil {
		return lease, job, err
	}

	refused := func() refusal { return l.roomRefusal(ctx, protect) }

	// THE ORDER'S PART IN A REFUSAL is the waiters the purchase had to leave room for;
	// with none, the allocator had no room for a purchase in turn, which a purchase out
	// of turn, keeping off the same held hosts, would not find either.
	if len(protect) == 0 {
		l.refuse(refused(), true)

		return nil, dispatch.Job{}, nil
	}

	return l.buyKeptOutOfTurn(ctx, cover, protect, refused)
}

// buyKeptOutOfTurn buys one pool member past the waiters in past, which the order
// refused this tier for, when a kept assignment no runner of this tier will take has
// waited KeptAssignmentUrgency: GitHub cancels it at five minutes however soon room
// frees, and a runner must register well before then to be given it (ADR-048).
// Otherwise, or when the allocator has no room either, it records why nothing was
// bought.
//
// THE OLDEST DEBT FIRST: not past a waiter holding a kept assignment received no later
// than this one, which a purchase out of turn would cost the room it has waited for at
// least as long. Without that a tier whose backlog is older than two minutes went past
// every waiter, and a wide shape waiting for a whole host never got one, its own
// assignment cancelled every five minutes meanwhile (Opus review, 2026-12-02; #157).
//
// PAST THE LINE AND NOTHING ELSE: it leaves no waiter a lease, and the allocator's
// escrow still applies the ceiling, the tier's cap, its target's share, the floors and
// the seal, in its one transaction. UNDER HOLD A HELD HOST STILL ONLY EMPTIES: the
// purchase keeps off it, because what runs there is what bounds its waiter's wait
// (#527), and every other host is open to the purchase anyway. ONE LEASE A KEPT
// ASSIGNMENT: the lease bought is a runner bound to no job, which covers it
// (uncoveredKept).
func (l *Listener) buyKeptOutOfTurn(ctx context.Context, cover keptCover, past []string,
	refused func() refusal,
) (*alloc.Lease, dispatch.Job, error) {
	urgent, ok := l.urgentKept(cover)
	if l.isDraining() || l.isQuiesced() || !ok {
		l.refuse(refused(), true)

		return nil, dispatch.Job{}, nil
	}

	if owed := l.order.owesLonger(past, urgent.ReceivedAt); owed != "" {
		l.refuse(refused(), true)
		l.log.Debug("not buying ahead of a waiter that has owed a runner at least as long",
			"tier", l.tier, "waiter", owed, "job", urgent.JobID)

		return nil, dispatch.Job{}, nil
	}

	// ESCROW ALREADY HELD IS TAKEN FIRST, as backPoolSlot takes it.
	l.mu.Lock()
	ready := len(l.acquiring) > 0 || len(l.held) > 0
	l.mu.Unlock()

	if !ready {
		if err := l.refillEscrowAs(ctx, l.capacity()+1, 1, func() alloc.Purchase {
			return l.order.purchaseFor(l.tier, nil)
		}); err != nil {
			return nil, dispatch.Job{}, err
		}
	}

	lease, job, err := l.assignPoolSlot(ctx)
	if err != nil {
		return nil, dispatch.Job{}, err
	}

	if lease == nil {
		l.refuse(l.roomRefusal(ctx, nil), true)

		return nil, dispatch.Job{}, nil
	}

	l.timings.keptBoughtOutOfTurn(l.tier)
	l.log.Info("bought a runner ahead of the admission order for an assignment GitHub cancels unless "+
		"a runner takes it soon", "tier", l.tier, "lease", lease.ID, "job", urgent.JobID, "past", past,
		"kept_for", l.clock().Sub(urgent.ReceivedAt).Round(time.Second))

	return lease, job, nil
}

// recountDemand counts again what this tier still wants after its runners
// changed, under the date the count already carries; a recount that cannot be
// read leaves it unknown.
func (l *Listener) recountDemand(ctx context.Context, desired int) {
	active, releases, err := l.alloc.ActiveRunnersAt(ctx, l.tier)

	l.mu.Lock()
	defer l.mu.Unlock()

	if err != nil {
		l.demandKnown = false

		return
	}

	l.waitingFor, l.demandKnown, l.demandReleases = max(desired-active, 0), true, releases
}

// poolLaunchBatch is how many pool members one pass starts at once on a tier
// served only by Firecracker, matching how many launches such a node runs at once.
const poolLaunchBatch = 4

// poolLaunch is one pool member bought and assigned, waiting to start.
type poolLaunch struct {
	lease *alloc.Lease
	job   dispatch.Job
}

// endBatchBuying closes a pool pass's purchases and, if it bought anything,
// re-dates the tier in the admission order once for the whole pass.
func (l *Listener) endBatchBuying() {
	l.mu.Lock()
	bought := l.batchBought
	l.batchBuying, l.batchBought = false, false
	l.mu.Unlock()

	if bought {
		l.order.bought(l.tier)
	}
}

// launchPool starts every member of batch at once and waits for all of them.
// Every launch is waited for even when one fails, because each has already
// been assigned its lease and has to settle it, success or not.
func (l *Listener) launchPool(ctx context.Context, batch []poolLaunch) error {
	if l.backgroundLaunches {
		for i := range batch {
			l.startLaunch(ctx, batch[i].lease, batch[i].job)
		}

		return nil
	}

	if len(batch) == 1 {
		return l.launch(ctx, batch[0].lease, batch[0].job)
	}

	errs := make([]error, len(batch))

	var wg sync.WaitGroup
	for i := range batch {
		wg.Go(func() { errs[i] = l.launch(ctx, batch[i].lease, batch[i].job) })
	}
	wg.Wait()

	return errors.Join(errs...)
}

// backPoolSlot buys the one lease the next pool member needs, at the moment it
// is needed, when nothing is already set aside for it.
//
// THIS IS WHERE CAPACITY IS RESERVED NOW, instead of in advance of an
// advertisement (steadyAdvertisement). The purchase is the allocator's ordinary
// atomic Escrow, so the ceiling, per-node fit, floors, max_concurrent, macOS
// slots and the admission seal all still decide it; a full or sealed fleet buys
// nothing, and the assigned job waits at GitHub until a later reconciliation
// can. ONE AT A TIME, because the loop that calls this launches what it buys
// before asking for another, so a burst of assignments never holds more than
// one lease it has not yet started.
//
// NOT WHILE DRAINING. A drain waits for the work it has and takes no more, and
// the drain-time reconciliation still runs; buying here would start a runner
// after the drain began, which it could only then destroy.
func (l *Listener) backPoolSlot(ctx context.Context) error {
	return l.backPoolSlotLeaving(ctx, nil)
}

// backPoolSlotLeaving is backPoolSlot for a purchase ahead of this tier's turn,
// leaving room for each waiter in protect.
func (l *Listener) backPoolSlotLeaving(ctx context.Context, protect []string) error {
	if l.isDraining() {
		return nil
	}

	l.mu.Lock()
	ready := len(l.acquiring) > 0 || len(l.held) > 0
	l.mu.Unlock()

	if ready {
		return nil
	}

	return l.refillEscrowLeaving(ctx, l.capacity()+1, 1, protect)
}

// backAssignment buys one lease for an assignment this listener holds no promise
// for, when no idle lease is held to take it: GitHub can assign a request after a
// restart, or one a control plane that is gone acquired. A lease bought for a job
// whose promise sits under another alias is idle afterwards, and the release after
// the message hands it back. Not while draining, for backPoolSlot's reason.
func (l *Listener) backAssignment(ctx context.Context, requestID int64) error {
	lost := l.backingLostNow()
	if l.isDraining() {
		l.refuse(refusal{draining: true}, false)
		l.backedBy(requestID, refusal{draining: true}, lost)

		return nil
	}

	l.mu.Lock()
	_, promised := l.acquiring[requestID]
	_, running := l.running[requestID]
	ready := promised || running || len(l.held) > 0
	l.mu.Unlock()

	if ready {
		l.backedBy(requestID, refusal{}, lost)

		return nil
	}

	// THIS PATH ASKS THE ORDER TOO. On GitHub.com a job arrives as an assignment
	// rather than an offer, so a stream of small direct assignments took every
	// fragment of room the longest-waiting tier was accumulating and fairness
	// protected only the pool path (#157). An assignment refused here is still
	// kept (keepAssignments): a later reconciliation buys its runner in its tier's
	// turn, or ahead of it once it is about to be lost to GitHub's pickup deadline
	// (buyKeptOutOfTurn, #950).
	//
	// AND WHATEVER REFUSES IT IS RECORDED for the decline that follows, which
	// otherwise could not say whether the order or the allocator refused (#248).
	where := l.admission(ctx)
	if !l.order.mayBuy(l.tier, where) {
		r := l.orderRefusal(where)
		l.refuse(r, false)
		l.backedBy(requestID, r, lost)

		return nil
	}

	if err := l.refillEscrowUngated(ctx, l.capacity()+1, 1); err != nil {
		return err
	}

	l.mu.Lock()
	bought := len(l.held) > 0
	l.mu.Unlock()

	if !bought {
		r := l.roomRefusal(ctx, nil)
		l.refuse(r, false)
		l.backedBy(requestID, r, lost)

		return nil
	}
	l.backedBy(requestID, refusal{}, lost)

	return nil
}

// askForAHold tells the order which hosts this waiting tier could be held, under the
// order that holds hosts. A tier the ceiling or its target's share refuses is waiting
// for room a hold cannot keep. A read that failed holds nothing: what withholds room
// from others is what a failed read must not keep doing, and nothing here may fail a
// reconciliation.
func (l *Listener) askForAHold(ctx context.Context, admission alloc.TierAdmission) {
	if !l.order.holds() {
		return
	}

	if admission.CeilingBound || admission.ShareBound {
		l.order.mayHold(l.tier, nil)

		return
	}

	candidates, behindAsLarge, err := l.alloc.HoldCandidates(ctx, l.tier, l.order.heldAgainst(l.tier), l.order.ownHold(l.tier))
	if err != nil {
		l.log.Warn("could not read which host to hold for this waiting tier", "tier", l.tier, "error", err)
	}

	if behindAsLarge {
		l.order.behindAsLarge(l.tier)

		return
	}

	l.order.mayHold(l.tier, candidates)
}

// admission is what the order needs to know about this tier: whether room could
// ever reach it, and the hosts it competes for.
//
// A READ THAT FAILED IS NOT A WAY PAST THE ORDER, and it is not a refusal
// either. The tier is kept eligible, because a ledger that could not be read is
// no evidence that room can never reach it, and the queue decides who buys first
// rather than whether a purchase is safe (the allocator's atomic escrow does
// that). Its host set is unknown, which competes with every waiter, so such a
// purchase is still refused whenever another tier is ahead of it.
func (l *Listener) admission(ctx context.Context) alloc.TierAdmission {
	if l.alloc == nil || !l.order.gates() {
		return alloc.TierAdmission{CanGrow: true}
	}

	return admissionOf(ctx, l.alloc, l.tier, l.log)
}

// admissionOf reads one tier's admission, and a read that failed as an
// eligible tier with an unknown host set (see Listener.admission).
func admissionOf(ctx context.Context, a *alloc.Allocator, tier string, log *slog.Logger) alloc.TierAdmission {
	admission, err := a.AdmissionFor(ctx, tier)
	if err != nil {
		log.Warn("could not read which tiers room could reach; admitting this purchase",
			"tier", tier, "error", err)

		return alloc.TierAdmission{CanGrow: true}
	}

	return admission
}

func (l *Listener) activePoolMembers(ctx context.Context) (int, error) {
	active, err := l.alloc.ActiveRunnerLeases(ctx, l.tier)
	if err != nil {
		return 0, fmt.Errorf("server: read runner pool for %s assignment: %w", l.tier, err)
	}

	return active, nil
}

// assignPoolSlot turns one escrowed lease into a physical runner whose durable
// identity is the lease rather than one entry from GitHub's truncated message.
func (l *Listener) assignPoolSlot(ctx context.Context) (*alloc.Lease, dispatch.Job, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	var (
		lease     *alloc.Lease
		promiseID int64
	)
	for id, promised := range l.acquiring {
		if lease == nil || promised.at.Before(l.acquiring[promiseID].at) ||
			(promised.at.Equal(l.acquiring[promiseID].at) && id < promiseID) {
			lease = promised.lease
			promiseID = id
		}
	}
	fromPromise := lease != nil
	if !fromPromise {
		if len(l.held) == 0 {
			return nil, dispatch.Job{}, nil
		}
		lease = l.held[0]
	}

	requestID, err := l.alloc.IdentifyPoolSlot(ctx, lease.ID)
	if err != nil {
		return nil, dispatch.Job{}, fmt.Errorf("server: identify pool slot for lease %s: %w", lease.ID, err)
	}
	if err := l.alloc.Assign(ctx, lease.ID, lease.Epoch, 0, requestID); err != nil {
		return nil, dispatch.Job{}, fmt.Errorf("server: assign pool slot lease %s: %w", lease.ID, err)
	}

	if fromPromise {
		delete(l.acquiring, promiseID)
	} else {
		l.held = l.held[1:]
	}
	delete(l.heldOrder, lease.ID)
	l.running[requestID] = lease

	return lease, dispatch.Job{RequestID: requestID}, nil
}

// retirePoolMember removes routing before compute, then returns its capacity.
// The retiring row is the crash-recovery journal: any failed phase is retried on
// the next scale-set message before another idle member is selected.
func (l *Listener) retirePoolMember(ctx context.Context, member alloc.PoolRunner) {
	if l.retirementHeld(ctx, member) {
		return
	}

	lease, err := l.alloc.Lease(ctx, member.LeaseID)
	if err != nil && !errors.Is(err, alloc.ErrLeaseNotFound) {
		l.log.Error("could not read a retiring pool member's lease", "tier", l.tier,
			"runner", member.RunnerName, "lease", member.LeaseID, "error", err)
		return
	}
	if errors.Is(err, alloc.ErrLeaseNotFound) {
		lease = nil
	}
	// UNKNOWN WHERE A DRAIN READS IT BEFORE THE LEASE CAN GO, on every path
	// here, a retry of the journal included: this member may be the runner the
	// published count had covering an assigned job, and once its lease is
	// released the ledger can be quiet beside that count of none. A publication
	// that did not land releases nothing, and the journal retries.
	if lease != nil {
		if err := l.forgetDemand(ctx); err != nil {
			l.log.Error("could not record this tier's demand as unknown before retiring a pool member; "+
				"its retirement is retried", "tier", l.tier, "runner", member.RunnerName, "error", err)
			return
		}
	}
	job := dispatch.Job{RequestID: member.LaunchRequestID, RunnerID: member.RunnerID,
		RunnerName: member.RunnerName}
	if err := l.destroyCompleted(ctx, job, lease, alloc.PhaseDone); err != nil {
		if errors.Is(err, dispatch.ErrCustody) {
			// KEPT UNTIL CUSTODY SETTLES. A recovery tombstone is the fence that
			// stops a delayed JobStarted recreating a busy binding after the node
			// was already told to tear this guest down. The next reconciliation
			// retries and forgets it only after custody no longer owns compute.
			l.dropPoolMember(member)
			return
		}
		// A REFUSAL BECAUSE THE RUNNER IS RUNNING A JOB IS GITHUB'S WORD THAT IT
		// IS NOT IDLE. The removal comes before any compute is touched, so the
		// member is journaled busy with that job unknown and its delayed JobStarted
		// binds it; left retiring, the JobStarted is refused and the claim retried
		// against a runner mid-job on every message (#598).
		if errors.Is(err, ErrRunnerBusy) && member.ActualRequestID == 0 {
			if reinstateErr := l.alloc.ReinstateBusyPoolRunner(ctx, member.LeaseID); reinstateErr != nil {
				l.log.Error("GitHub refused to remove an idle pool member because it is running a job, and "+
					"it could not be journaled busy; its retirement is retried", "tier", l.tier,
					"runner", member.RunnerName, "error", errors.Join(err, reinstateErr))
				return
			}
			l.mu.Lock()
			if l.reinstated == nil {
				l.reinstated = map[string]time.Time{}
			}
			l.reinstated[member.LeaseID] = l.clock()
			l.mu.Unlock()
			l.log.Warn("GitHub refused to remove an idle pool member because it is running a job billet has "+
				"not heard of yet; keeping it busy until that job's start and completion settle it",
				"tier", l.tier, "runner", member.RunnerName, "lease", member.LeaseID)
			return
		}
		l.log.Error("could not retire an idle pool member; its capacity stays held", "tier", l.tier,
			"runner", member.RunnerName, "error", err)
		return
	}
	if lease != nil {
		if err := l.releaseAbsent(ctx, member.LaunchRequestID, lease, alloc.PhaseDone, ""); !releaseSettled(err) {
			l.log.Error("could not release a retired pool member; its capacity stays held", "tier", l.tier,
				"runner", member.RunnerName, "lease", lease.ID, "error", err)
			return
		}
	}
	if err := l.alloc.ForgetPoolRunner(ctx, member.LeaseID); err != nil {
		l.log.Warn("a retired pool member's journal could not be removed", "tier", l.tier,
			"runner", member.RunnerName, "error", err)
		return
	}
	l.dropPoolMember(member)
}

// undate forgets GitHub's word on the statistics in hand: the count made from
// them is unknown until counted again, and undated until an empty exchange sent
// with the advertisement withdrawn vouches for what it is counted from.
func (l *Listener) undate() {
	l.observedAt = time.Time{}

	l.mu.Lock()
	l.demandKnown, l.demandAt = false, time.Time{}
	l.mu.Unlock()
}

// forgetDemand publishes this tier's demand as unknown until the next
// reconciliation counts it again.
func (l *Listener) forgetDemand(ctx context.Context) error {
	l.mu.Lock()
	l.demandKnown = false
	l.mu.Unlock()

	return l.publishCapacity(ctx, nil, "")
}

const (
	// reinstatedRecheck is how long a member busy with its job unknown waits for
	// the JobStarted that would name it before its removal is asked again: the
	// one measured arrived four minutes late (2026-10-20).
	reinstatedRecheck = 10 * time.Minute
	// reinstatedPerPass bounds how many such removals one reconciliation asks.
	reinstatedPerPass = 2
)

// recheckReinstated asks again to remove a member this listener reinstated busy
// whose job has not named itself, so a JobStarted and a completion that were
// both lost do not hold its capacity, its pool slot and a drain for ever. THE
// REMOVAL IS STILL THE PROOF and the clock only when it is asked: a refusal
// reinstates it again, and only a removal GitHub carries out tears it down,
// through the same retirement the retiring retry used before members were
// reinstated. The watch is read against the pool's rows on each pass, so a
// member bound to its job or whose row is gone leaves it.
//
// ONLY WHAT THIS PROCESS REINSTATED, never a runner recovered busy after a
// restart: recovery inspects that one at GitHub on the node's adoption, and the
// retirement here destroys by request, which after a restart cannot tell an
// unreachable holder from no compute at all. A restart therefore leaves a
// reinstated member as recovery leaves its own, waiting for its job's start or
// completion.
func (l *Listener) recheckReinstated(ctx context.Context, runners []alloc.PoolRunner) {
	now := l.clock()

	l.mu.Lock()
	watched := make(map[string]time.Time, len(l.reinstated))
	var due []alloc.PoolRunner
	for i := range runners {
		member := runners[i]
		since, reinstated := l.reinstated[member.LeaseID]
		if !reinstated || member.ActualRequestID != 0 || member.RunID != 0 || member.JobID != "" {
			continue
		}
		watched[member.LeaseID] = since
		if member.Status != alloc.PoolRunnerBusy {
			continue
		}
		if now.Sub(since) >= reinstatedRecheck && len(due) < reinstatedPerPass {
			due = append(due, member)
		}
	}
	l.reinstated = watched
	l.mu.Unlock()

	for i := range due {
		member := &due[i]
		if err := l.alloc.RetirePoolRunner(ctx, member.LeaseID); err != nil {
			l.log.Error("could not claim a pool member busy with an unknown job to ask its removal again",
				"tier", l.tier, "runner", member.RunnerName, "error", err)
			continue
		}
		member.Status = alloc.PoolRunnerRetiring
		l.retirePoolMember(ctx, *member)
	}
}

func (l *Listener) dropPoolMember(member alloc.PoolRunner) {
	l.mu.Lock()
	delete(l.reinstated, member.LeaseID)
	delete(l.running, member.LaunchRequestID)
	delete(l.runningJobs, member.LaunchRequestID)
	delete(l.acquiring, member.LaunchRequestID)
	delete(l.confirmed, member.LeaseID)
	l.mu.Unlock()
}

// restorePoolLease reconnects restart-safe pool identity to the completion
// machinery, whose durable result record must carry the exact lease and epoch.
// Without this handoff a post-restart completion could destroy compute and then
// forget which capacity it had proved safe to release.
func (l *Listener) restorePoolLease(ctx context.Context, binding alloc.PoolRunner) error {
	lease, err := l.alloc.Lease(ctx, binding.LeaseID)
	if errors.Is(err, alloc.ErrLeaseNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: cannot restore completed runner %q lease %s: %w",
			ErrUntrustworthySession, binding.RunnerName, binding.LeaseID, err)
	}
	if lease.Tier != l.tier || lease.RequestID != binding.LaunchRequestID {
		return fmt.Errorf("%w: pool runner %q lease %s identifies tier %q request %d, want tier %q request %d",
			ErrUntrustworthySession, binding.RunnerName, binding.LeaseID, lease.Tier,
			lease.RequestID, l.tier, binding.LaunchRequestID)
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if prior := l.running[binding.LaunchRequestID]; prior != nil && prior.ID != lease.ID {
		return fmt.Errorf("%w: request %d is already bound to lease %s, not pool lease %s",
			ErrUntrustworthySession, binding.LaunchRequestID, prior.ID, lease.ID)
	}
	// This lease is now managed in running, so it is no longer adopted compute;
	// dropping it here avoids a one-iteration double-count before the next
	// refreshAdoptedCapacity would reconcile it.
	delete(l.adopted, lease.ID)
	l.running[binding.LaunchRequestID] = lease

	return nil
}

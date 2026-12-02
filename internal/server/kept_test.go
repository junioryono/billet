package server

import (
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/dispatch"
	"github.com/junioryono/billet/internal/state"
)

// These are #950: billet keeps every direct assignment it acknowledges, and buys a runner
// for one ahead of the admission order before GitHub's pickup deadline takes it back.

// keptClock is a listener clock a test moves.
type keptClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *keptClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.at
}

func (c *keptClock) set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.at = at
}

// keptStage is the contention every test here starts from, under fair: the small tier
// ran two 4 vCPU jobs under an 8 vCPU ceiling, the large tier has waited since for its
// 8 vCPU, and one small job has just finished, so 4 vCPU are free and the order holds
// them for the large tier. Then GitHub assigns the small tier one more job, J-kept,
// which billet keeps at start on the small tier's clock.
type keptStage struct {
	a       *alloc.Allocator
	db      *state.DB
	lines   *logLines
	timings *recordedTimings
	small   *Listener
	large   *Listener
	clock   *keptClock
	start   time.Time
	server  *Server
}

func stageKept(t *testing.T) *keptStage {
	t.Helper()

	db := openState(t)

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, contenders())
	if err != nil {
		t.Fatal(err)
	}

	registerHost(t, a)

	st := &keptStage{a: a, db: db, lines: &logLines{}, timings: &recordedTimings{},
		clock: &keptClock{}, start: time.Date(2026, 12, 2, 2, 5, 0, 0, time.UTC)}
	st.clock.set(st.start)

	timings := &ListenerTimings{}
	timings.Observe(st.timings)

	logger := slog.New(slog.NewJSONHandler(st.lines, &slog.HandlerOptions{Level: slog.LevelInfo}))
	st.server = New(a, nil, contenders(), "kept-test", logger, WithNodeRunner(&launchLog{}),
		WithAdmissionOrder(config.AdmissionFair), WithListenerTimings(timings), WithListenerClock(st.clock.now))

	st.small = st.listener(contenders()[0].Label)
	st.large = st.listener(contenders()[1].Label)

	if err := st.small.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("small tier reconcile: %v", err)
	}

	if err := st.large.reconcilePool(t.Context(), 1); err != nil {
		t.Fatalf("large tier reconcile: %v", err)
	}

	freeOneLease(t, a)

	if err := st.small.handle(t.Context(), directlyAssigned(1, "J-kept", 2)); err != nil {
		t.Fatalf("small tier handle: %v", err)
	}

	if open := st.openLeases(t); open != 1 {
		t.Fatalf("the stage holds %d small leases; want the one still running, the order having refused "+
			"J-kept", open)
	}

	return st
}

// listener builds a tier's listener as the control plane does.
func (st *keptStage) listener(tier string) *Listener {
	return NewListener(st.a, tier, &fakeSession{}, st.server.listenerOpts(nil)...)
}

// openLeases is how many runners the small tier holds.
func (st *keptStage) openLeases(t *testing.T) int {
	t.Helper()

	n, err := st.a.ActiveRunnerLeases(t.Context(), contenders()[0].Label)
	if err != nil {
		t.Fatalf("ActiveRunnerLeases: %v", err)
	}

	return n
}

// A KEPT ASSIGNMENT WAITS ITS TIER'S TURN FOR TWO MINUTES, THEN BUYS ONE RUNNER AHEAD OF
// IT, and no more: GitHub cancels an assignment no runner took at five minutes however
// soon room frees, and a runner must register well before then to be given it. The
// large tier the order holds the room for loses it, which is the trade ADR-045 makes.
func TestAKeptAssignmentBuysAheadOfTheOrderOnceUrgent(t *testing.T) {
	t.Parallel()

	st := stageKept(t)

	kept, err := st.a.KeptAssignments(t.Context(), contenders()[0].Label)
	if err != nil || len(kept) != 1 || kept[0].JobID != "J-kept" || !kept[0].ReceivedAt.Equal(st.start) {
		t.Fatalf("the ledger keeps %+v, %v; want J-kept received at %s", kept, err, st.start)
	}

	// BEFORE TWO MINUTES IT WAITS ITS TURN, however often the tier reconciles.
	st.clock.set(st.start.Add(KeptAssignmentUrgency - time.Second))

	if err := st.small.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("reconcile before urgency: %v", err)
	}

	if open := st.openLeases(t); open != 1 {
		t.Fatalf("the small tier bought before its kept assignment was urgent: %d leases", open)
	}

	// AT TWO MINUTES IT BUYS ONE, PAST THE WAITING LARGE TIER.
	st.clock.set(st.start.Add(KeptAssignmentUrgency))

	for range 3 {
		if err := st.small.reconcilePool(t.Context(), 2); err != nil {
			t.Fatalf("reconcile at urgency: %v", err)
		}
	}

	if open := st.openLeases(t); open != 2 {
		t.Fatalf("the small tier holds %d leases once its kept assignment was urgent; want exactly one more, "+
			"since GitHub's count wants one", open)
	}

	if st.timings.outOfTurn != 1 {
		t.Errorf("counted %d purchases out of turn; want 1", st.timings.outOfTurn)
	}

	if bought := st.lines.with(t, "bought a runner ahead of the admission order"); len(bought) != 1 {
		t.Errorf("logged %d purchases out of turn; want 1: %v", len(bought), bought)
	}
}

// A KEPT ASSIGNMENT GITHUB'S COUNT NO LONGER WANTS BUYS NOTHING OUT OF TURN: the
// assignments a count says wait are the newest, since a runner takes the oldest, so a
// row whose end billet never heard (cancelled while billet was away, say) is among the
// oldest and counted as taken. Only the newest, here not yet urgent, could buy.
func TestAKeptAssignmentGitHubsCountNoLongerWantsBuysNothing(t *testing.T) {
	t.Parallel()

	st := stageKept(t)
	fresh := st.start.Add(time.Hour)

	st.clock.set(fresh)

	// ONE JOB RUNS AND ONE WAITS, BY GITHUB'S COUNT: the new assignment.
	if err := st.small.handle(t.Context(), directlyAssigned(2, "J-new", 2)); err != nil {
		t.Fatalf("handle the new assignment: %v", err)
	}

	if open := st.openLeases(t); open != 1 || st.timings.outOfTurn != 0 {
		t.Fatalf("an hour-old row GitHub's count does not want bought out of turn: %d leases, %d bought",
			open, st.timings.outOfTurn)
	}

	// AND THE NEW ONE, ONCE URGENT, BUYS ITS OWN.
	st.clock.set(fresh.Add(KeptAssignmentUrgency))

	if err := st.small.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if open := st.openLeases(t); open != 2 || st.timings.outOfTurn != 1 {
		t.Fatalf("the new kept assignment, urgent, left %d leases and %d bought out of turn; want one bought",
			open, st.timings.outOfTurn)
	}
}

// A KEPT ASSIGNMENT ENDS ONLY ON GITHUB'S WORD, here its cancellation of one no runner
// took, which is counted and said; and the job's reassignment, a new job id, is kept
// afresh, its own two minutes counted from its own receipt.
func TestAKeptAssignmentEndsOnGitHubsWordAndItsReassignmentIsKeptAfresh(t *testing.T) {
	t.Parallel()

	st := stageKept(t)
	tier := contenders()[0].Label
	deadline := st.start.Add(5 * time.Minute)

	st.clock.set(deadline)

	if err := st.small.handle(t.Context(), &Message{
		MessageID:  2,
		Statistics: &Statistics{TotalAssignedJobs: 2},
		Completed:  []dispatch.Job{{JobID: "J-kept", Result: "canceled"}},
		Assigned:   []dispatch.Job{{JobID: "J-again"}},
	}); err != nil {
		t.Fatalf("handle the cancellation and reassignment: %v", err)
	}

	kept, err := st.a.KeptAssignments(t.Context(), tier)
	if err != nil || len(kept) != 1 || kept[0].JobID != "J-again" || !kept[0].ReceivedAt.Equal(deadline) {
		t.Fatalf("after the cancellation the ledger keeps %+v, %v; want only J-again, received at %s", kept,
			err, deadline)
	}

	if st.timings.cancelled != 1 {
		t.Errorf("counted %d kept assignments cancelled; want 1", st.timings.cancelled)
	}

	if said := st.lines.with(t, "GitHub cancelled a kept assignment no runner took"); len(said) != 1 ||
		stringAttr(said[0], "job") != "J-kept" {
		t.Errorf("logged %v; want the one cancellation, naming J-kept", said)
	}

	// THE REASSIGNMENT'S TWO MINUTES ARE ITS OWN: the purchase the first assignment
	// would have earned long ago is not made for it now.
	if err := st.small.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if open := st.openLeases(t); open != 1 {
		t.Fatalf("the reassignment bought out of turn at once: %d leases", open)
	}
}

// A RESTART HONOURS WHAT AN EARLIER PROCESS KEPT, from when that process received it: a
// listener built afresh on the same ledger buys out of turn at the first assignment's two
// minutes with no message of its own.
func TestARestartedListenerHonoursAKeptAssignment(t *testing.T) {
	t.Parallel()

	st := stageKept(t)
	successor := st.listener(contenders()[0].Label)

	st.clock.set(st.start.Add(KeptAssignmentUrgency))

	if err := successor.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("the successor's reconcile: %v", err)
	}

	if open := st.openLeases(t); open != 2 {
		t.Fatalf("a successor holds %d small leases at the kept assignment's two minutes; want the one bought "+
			"for it", open)
	}
}

// A SEALED DEPLOYMENT BUYS NOTHING OUT OF TURN EITHER: the urgent purchase is the
// allocator's escrow, which the seal refuses, and the listener carries on.
func TestASealRefusesAKeptAssignmentsPurchase(t *testing.T) {
	t.Parallel()

	st := stageKept(t)

	if _, err := st.db.Seal(t.Context(), state.SealRequest{
		Provenance: state.ProvenanceOperator, Reason: "draining", Actor: "ops",
	}); err != nil {
		t.Fatalf("Seal: %v", err)
	}

	st.clock.set(st.start.Add(KeptAssignmentUrgency))

	if err := st.small.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("a sealed reconcile returned %v; a seal is not an error", err)
	}

	if open := st.openLeases(t); open != 1 || st.timings.outOfTurn != 0 {
		t.Fatalf("a sealed deployment holds %d small leases and bought %d out of turn", open,
			st.timings.outOfTurn)
	}
}

// AN OFFER'S ASSIGNMENT IS NOT KEPT: billet acquired it against escrow it holds, which
// GHES's protocol does, and only GitHub.com's direct assignment is owed a runner billet
// never bought.
func TestOnlyADirectAssignmentIsKept(t *testing.T) {
	t.Parallel()

	st := stageKept(t)

	if err := st.small.keepAssignments(t.Context(), []resolvedJob{
		{protocolID: 41, job: dispatch.Job{RequestID: 41, JobID: "offered"}},
	}); err != nil {
		t.Fatalf("keepAssignments: %v", err)
	}

	kept, err := st.a.KeptAssignments(t.Context(), contenders()[0].Label)
	if err != nil || len(kept) != 1 || kept[0].JobID != "J-kept" {
		t.Fatalf("the ledger keeps %+v, %v; want only J-kept", kept, err)
	}
}

// THE LOOP IS WOKEN WHEN A KEPT ASSIGNMENT TURNS URGENT, so its purchase does not wait
// for the next poll, which can be most of a minute; on the wall clock, in a bubble.
func TestTheLoopWakesWhenAKeptAssignmentTurnsUrgent(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		db := openState(t)

		a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, contenders())
		if err != nil {
			t.Fatal(err)
		}

		l := NewListener(a, contenders()[0].Label, &fakeSession{})
		l.kept.loaded = true
		l.kept.rows = []alloc.KeptAssignment{{JobID: "J", RequestID: -1, ReceivedAt: time.Now()}}

		l.armKeptWake(1, 0)
		defer l.stopKeptWake()

		time.Sleep(KeptAssignmentUrgency - time.Second)

		if len(l.loopWake) != 0 {
			t.Fatal("the loop was woken before the kept assignment was urgent")
		}

		time.Sleep(time.Second)
		synctest.Wait()

		if len(l.loopWake) != 1 {
			t.Fatal("the loop was not woken when the kept assignment turned urgent")
		}
	})
}

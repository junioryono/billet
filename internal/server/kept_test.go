package server

import (
	"database/sql"
	"log/slog"
	"slices"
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
// for one ahead of the admission order before GitHub's pickup deadline takes it back,
// the oldest debt first.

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

const (
	keptSmall = "a-small"
	keptLarge = "b-large"
)

// keptStage is the contention every test here starts from, under fair: under an 8 vCPU
// ceiling the small tier filled the fleet, the large tier has waited since for its 8
// vCPU, and every small job but one has finished, its runner now running a job. The
// order holds what freed for the large tier. Then GitHub assigns the small tier one more
// job, J-kept, which billet keeps at start on the listeners' clock.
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

// stageKept stages the contention with a small tier of smallVCPU. With wall the
// listeners keep the wall clock, as a deployment's do, for a test in a bubble.
func stageKept(t *testing.T, smallVCPU int, wall bool) *keptStage {
	t.Helper()

	db := openState(t)
	tiers := []config.Tier{tierOf(keptSmall, smallVCPU), tierOf(keptLarge, 8)}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 64 * config.GiB}, tiers)
	if err != nil {
		t.Fatal(err)
	}

	registerHost(t, a)

	st := &keptStage{a: a, db: db, lines: &logLines{}, timings: &recordedTimings{},
		clock: &keptClock{}, start: time.Date(2026, 12, 2, 2, 5, 0, 0, time.UTC)}
	st.clock.set(st.start)

	timings := &ListenerTimings{}
	timings.Observe(st.timings)

	opts := []ControlPlaneOption{WithNodeRunner(&launchLog{}), WithAdmissionOrder(config.AdmissionFair),
		WithListenerTimings(timings)}
	if !wall {
		opts = append(opts, WithListenerClock(st.clock.now))
	} else {
		st.start = time.Now()
	}

	logger := slog.New(slog.NewJSONHandler(st.lines, &slog.HandlerOptions{Level: slog.LevelDebug}))
	st.server = New(a, nil, tiers, "kept-test", logger, opts...)

	st.small = st.listener(keptSmall)
	st.large = st.listener(keptLarge)

	fill := 8 / smallVCPU
	if err := st.small.reconcilePool(t.Context(), fill); err != nil {
		t.Fatalf("small tier reconcile: %v", err)
	}

	if err := st.large.reconcilePool(t.Context(), 1); err != nil {
		t.Fatalf("large tier reconcile: %v", err)
	}

	runners, err := a.PoolRunners(t.Context(), keptSmall)
	if err != nil || len(runners) != fill {
		t.Fatalf("the small tier's pool is %v, %v; want %d members", runners, err, fill)
	}

	for i := range runners[1:] {
		st.finish(t, runners[1+i])
	}

	// THE ONE STILL THERE IS RUNNING A JOB, so it covers no kept assignment.
	if err := st.small.handle(t.Context(), &Message{MessageID: 1, Statistics: &Statistics{TotalAssignedJobs: 1},
		Started: []dispatch.Job{{RunnerID: 4242, RunnerName: runners[0].RunnerName, JobID: "J-running", RunID: 9}},
	}); err != nil {
		t.Fatalf("start the running job: %v", err)
	}

	if err := st.small.handle(t.Context(), &Message{MessageID: 2, Statistics: &Statistics{TotalAssignedJobs: 2},
		Assigned: []dispatch.Job{{JobID: "J-kept", RunID: 10}},
	}); err != nil {
		t.Fatalf("small tier handle: %v", err)
	}

	if open := st.openLeases(t); open != 1 {
		t.Fatalf("the stage holds %d small runners; want the one running, the order having refused J-kept", open)
	}

	return st
}

// keptSets are the stage's tiers' scale sets' ids, which their kept assignments are
// keyed by.
var keptSets = map[string]int{keptSmall: 101, keptLarge: 102}

// listener builds a tier's listener as the control plane does, on its tier's scale set.
func (st *keptStage) listener(tier string) *Listener {
	return NewListener(st.a, tier, &fakeSession{},
		append(st.server.listenerOpts(nil), WithScaleSetID(keptSets[tier]))...)
}

// finish ends a small runner and hands its lease back, as a job's completion does.
func (st *keptStage) finish(t *testing.T, r alloc.PoolRunner) {
	t.Helper()

	lease, err := st.a.Lease(t.Context(), r.LeaseID)
	if err != nil {
		t.Fatalf("read lease %s: %v", r.LeaseID, err)
	}

	if err := st.a.ForgetPoolRunner(t.Context(), lease.ID); err != nil {
		t.Fatalf("forget pool runner %s: %v", lease.ID, err)
	}

	if err := st.a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseDone); err != nil {
		t.Fatalf("release lease %s: %v", lease.ID, err)
	}
}

// openLeases is how many runners the small tier holds.
func (st *keptStage) openLeases(t *testing.T) int {
	t.Helper()

	n, err := st.a.ActiveRunnerLeases(t.Context(), keptSmall)
	if err != nil {
		t.Fatalf("ActiveRunnerLeases: %v", err)
	}

	return n
}

// keptJobs is the small tier's kept assignments' job ids, by the ledger.
func (st *keptStage) keptJobs(t *testing.T) []string {
	t.Helper()

	kept, err := st.a.KeptAssignments(t.Context(), st.small.keptSet())
	if err != nil {
		t.Fatalf("KeptAssignments: %v", err)
	}

	var ids []string
	for _, k := range kept {
		ids = append(ids, k.JobID)
	}

	return ids
}

// A KEPT ASSIGNMENT WAITS ITS TIER'S TURN FOR TWO MINUTES, THEN BUYS ONE RUNNER AHEAD OF
// IT, and no more: GitHub cancels an assignment no runner took at five minutes however
// soon room frees, and a runner must register well before then to be given it. The
// large tier the order holds the room for loses it, which is the trade ADR-048 makes.
func TestAKeptAssignmentBuysAheadOfTheOrderOnceUrgent(t *testing.T) {
	t.Parallel()

	st := stageKept(t, 4, false)

	kept, err := st.a.KeptAssignments(t.Context(), st.small.keptSet())
	if err != nil || len(kept) != 1 || kept[0].JobID != "J-kept" || !kept[0].ReceivedAt.Equal(st.start) {
		t.Fatalf("the ledger keeps %+v, %v; want J-kept received at %s", kept, err, st.start)
	}

	// BEFORE TWO MINUTES IT WAITS ITS TURN, however often the tier reconciles.
	st.clock.set(st.start.Add(KeptAssignmentUrgency - time.Second))

	if err := st.small.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("reconcile before urgency: %v", err)
	}

	if open := st.openLeases(t); open != 1 {
		t.Fatalf("the small tier bought before its kept assignment was urgent: %d runners", open)
	}

	// AT TWO MINUTES IT BUYS ONE, PAST THE WAITING LARGE TIER.
	st.clock.set(st.start.Add(KeptAssignmentUrgency))

	for range 3 {
		if err := st.small.reconcilePool(t.Context(), 2); err != nil {
			t.Fatalf("reconcile at urgency: %v", err)
		}
	}

	if open := st.openLeases(t); open != 2 {
		t.Fatalf("the small tier holds %d runners once its kept assignment was urgent; want one more", open)
	}

	if st.timings.outOfTurn != 1 {
		t.Errorf("counted %d purchases out of turn; want 1", st.timings.outOfTurn)
	}

	if bought := st.lines.with(t, "bought a runner ahead of the admission order"); len(bought) != 1 ||
		stringAttr(bought[0], "job") != "J-kept" {
		t.Errorf("logged %v; want the one purchase out of turn, for J-kept", bought)
	}
}

// ONE KEPT ASSIGNMENT BUYS ONE RUNNER OUT OF TURN, however many GitHub's count says
// wait: the runner bought covers it, so the next purchase of the pass finds nothing
// uncovered. Before, a count running ahead of the kept rows left the one row uncovered
// after each purchase, and it bought the whole deficit (Codex review, 2026-12-02).
func TestOneKeptAssignmentBuysOneRunnerOutOfTurn(t *testing.T) {
	t.Parallel()

	st := stageKept(t, 2, false)
	st.clock.set(st.start.Add(time.Hour))

	// FOUR ASSIGNED BY GITHUB'S COUNT, ONE RUNNING AND THREE WAITING, ROOM FOR THREE, one
	// of them kept.
	if err := st.small.reconcilePool(t.Context(), 4); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if open := st.openLeases(t); open != 2 || st.timings.outOfTurn != 1 {
		t.Fatalf("one kept assignment left %d runners and %d bought out of turn; want one bought", open,
			st.timings.outOfTurn)
	}
}

// A ROW WHOSE END BILLET NEVER HEARD BUYS NOTHING PAST GITHUB'S COUNT: only as many kept
// assignments as the count says wait are acted on, the newest, so a stale row, among
// the oldest, is left out. Acted on, the runner bought for it took a real assignment,
// the row was uncovered again, and its tier bought out of turn on every job (Opus
// review, 2026-12-02).
func TestAStaleKeptAssignmentBuysNothingPastGitHubsCount(t *testing.T) {
	t.Parallel()

	st := stageKept(t, 4, false)

	if err := st.a.KeepAssignments(t.Context(), st.small.keptSet(), []alloc.KeptAssignment{
		{JobID: "J-stale", RunID: 3, RequestID: -99, ReceivedAt: st.start.Add(-time.Hour)},
	}); err != nil {
		t.Fatalf("keep the stale row: %v", err)
	}

	successor := st.listener(keptSmall)
	st.clock.set(st.start.Add(time.Minute))

	// ONE RUNNING AND ONE WAITING, BY GITHUB'S COUNT: J-kept, not urgent yet.
	if err := successor.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if open := st.openLeases(t); open != 1 || st.timings.outOfTurn != 0 {
		t.Fatalf("an hour-old row beyond GitHub's count bought out of turn: %d runners, %d bought", open,
			st.timings.outOfTurn)
	}
}

// A TIER WHOSE DEBT CANNOT BE TOLD IS GONE PAST BY NOBODY: its rows or runners could not
// be read, and it may owe the oldest debt of all (Codex review, 2026-12-02).
func TestAnUnreadDebtHoldsBackEveryUrgentAssignment(t *testing.T) {
	t.Parallel()

	st := stageKept(t, 4, false)

	unread := st.listener(keptLarge)
	unread.publishKept(keptCover{known: true, desired: 1})

	if owed := st.server.order.owesLonger([]string{keptLarge}, st.start.Add(-time.Hour)); owed != keptLarge {
		t.Fatalf("a tier whose rows were never read is owed %q; want it to hold everyone back", owed)
	}

	// A TIER WHOSE ROWS WERE READ, owing nothing, and then whose runners could not be
	// counted: from no debt to an unknown one.
	read := st.listener(keptSmall)
	read.loadKept(t.Context())
	read.publishKept(keptCover{known: true})

	if owed := st.server.order.owesLonger([]string{keptSmall}, st.start.Add(time.Hour)); owed != "" {
		t.Fatalf("a tier whose rows were read and owe nothing is owed %q; want none", owed)
	}

	read.publishKept(keptCover{})

	if owed := st.server.order.owesLonger([]string{keptSmall}, st.start.Add(time.Hour)); owed != keptSmall {
		t.Fatalf("a tier whose runners could not be counted is owed %q; want it to hold everyone back", owed)
	}
}

// AN URGENT KEPT ASSIGNMENT DOES NOT GO PAST A WAITER THAT HAS OWED A RUNNER AT LEAST AS
// LONG, and goes past one that has owed it less (Opus review, 2026-12-02): among
// assignments about to be lost to GitHub's deadline, the oldest debt first, or a tier
// with a backlog older than two minutes would pass a wide waiter for good.
func TestAnUrgentKeptAssignmentGoesPastOnlyAYoungerDebt(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		name string
		// wide is when the large waiter's own assignment was received, against the
		// small one's at start.
		wide time.Duration
		buys bool
	}{
		{"the waiter's debt is older", -time.Minute, false},
		{"the waiter's debt is as old", 0, false},
		{"the waiter's debt is younger", 30 * time.Second, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			st := stageKept(t, 4, false)

			st.clock.set(st.start.Add(c.wide))

			if err := st.large.handle(t.Context(), &Message{MessageID: 1, Statistics: &Statistics{TotalAssignedJobs: 1},
				Assigned: []dispatch.Job{{JobID: "J-wide", RunID: 20}}}); err != nil {
				t.Fatalf("assign the large tier's job: %v", err)
			}

			st.clock.set(st.start.Add(KeptAssignmentUrgency + time.Minute))

			if err := st.large.reconcilePool(t.Context(), 1); err != nil {
				t.Fatalf("large tier reconcile: %v", err)
			}

			if err := st.small.reconcilePool(t.Context(), 2); err != nil {
				t.Fatalf("small tier reconcile: %v", err)
			}

			if bought := st.timings.outOfTurn == 1; bought != c.buys || st.openLeases(t) != 1+st.timings.outOfTurn {
				t.Fatalf("bought %d out of turn, the small tier holding %d runners; want a purchase %v",
					st.timings.outOfTurn, st.openLeases(t), c.buys)
			}
		})
	}
}

// A KEPT ASSIGNMENT ENDS ONLY ON GITHUB'S WORD, here its cancellation of one no runner
// took, which is counted and said; and the job's reassignment, a new job id, is kept
// afresh, its own two minutes counted from its own receipt.
func TestAKeptAssignmentEndsOnGitHubsWordAndItsReassignmentIsKeptAfresh(t *testing.T) {
	t.Parallel()

	st := stageKept(t, 4, false)
	deadline := st.start.Add(5 * time.Minute)

	st.clock.set(deadline)

	if err := st.small.handle(t.Context(), &Message{
		MessageID:  3,
		Statistics: &Statistics{TotalAssignedJobs: 2},
		Completed:  []dispatch.Job{{JobID: "J-kept", RunID: 10, Result: "canceled"}},
		Assigned:   []dispatch.Job{{JobID: "J-again", RunID: 10}},
	}); err != nil {
		t.Fatalf("handle the cancellation and reassignment: %v", err)
	}

	kept, err := st.a.KeptAssignments(t.Context(), st.small.keptSet())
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

	// THE REASSIGNMENT'S TWO MINUTES ARE ITS OWN.
	if err := st.small.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if open := st.openLeases(t); open != 1 {
		t.Fatalf("the reassignment bought out of turn at once: %d runners", open)
	}
}

// ONE MESSAGE THAT ASSIGNS AND CANCELS A JOB LEAVES NOTHING KEPT (C1): the assignment is
// kept before what the message's completions name is ended, or the row would be
// written after its end and stay for ever.
func TestAnAssignmentCancelledInItsOwnMessageIsNotKept(t *testing.T) {
	t.Parallel()

	st := stageKept(t, 4, false)

	if err := st.small.handle(t.Context(), &Message{
		MessageID:  3,
		Statistics: &Statistics{TotalAssignedJobs: 2},
		Assigned:   []dispatch.Job{{JobID: "J-once", RunID: 11}},
		Completed:  []dispatch.Job{{JobID: "J-once", RunID: 11, Result: "canceled"}},
	}); err != nil {
		t.Fatalf("handle: %v", err)
	}

	if got := st.keptJobs(t); !slices.Equal(got, []string{"J-kept"}) {
		t.Fatalf("the ledger keeps %v; want J-kept alone", got)
	}
}

// A START ENDS A KEPT ASSIGNMENT, whatever runner took it; and an event naming another
// run than the row's ends nothing.
func TestAStartEndsAKeptAssignmentAndAnotherRunsEventDoesNot(t *testing.T) {
	t.Parallel()

	st := stageKept(t, 4, false)

	if err := st.small.handle(t.Context(), &Message{MessageID: 3, Statistics: &Statistics{TotalAssignedJobs: 2},
		Completed: []dispatch.Job{{JobID: "J-kept", RunID: 99, Result: "canceled"}}}); err != nil {
		t.Fatalf("handle another run's cancellation: %v", err)
	}

	if got := st.keptJobs(t); !slices.Equal(got, []string{"J-kept"}) {
		t.Fatalf("another run's cancellation left %v kept; want J-kept still", got)
	}

	// A RUNNER THE POOL BOUGHT TAKES IT.
	st.clock.set(st.start.Add(KeptAssignmentUrgency))

	if err := st.small.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	runners, err := st.a.PoolRunners(t.Context(), keptSmall)
	if err != nil {
		t.Fatal(err)
	}

	var idle alloc.PoolRunner
	for i := range runners {
		if runners[i].Status == alloc.PoolRunnerIdle {
			idle = runners[i]
		}
	}

	if idle.RunnerName == "" {
		t.Fatalf("no idle runner to start the kept job: %+v", runners)
	}

	if err := st.small.handle(t.Context(), &Message{MessageID: 4, Statistics: &Statistics{TotalAssignedJobs: 2},
		Started: []dispatch.Job{{RunnerID: 4343, RunnerName: idle.RunnerName, JobID: "J-kept", RunID: 10}},
	}); err != nil {
		t.Fatalf("handle the start: %v", err)
	}

	if got := st.keptJobs(t); len(got) != 0 {
		t.Fatalf("after its start the ledger keeps %v; want nothing", got)
	}
}

// A RESTART HONOURS WHAT AN EARLIER PROCESS KEPT, from when that process received it: a
// listener built afresh on the same ledger buys out of turn at the first assignment's two
// minutes with no message of its own.
func TestARestartedListenerHonoursAKeptAssignment(t *testing.T) {
	t.Parallel()

	st := stageKept(t, 4, false)
	successor := st.listener(keptSmall)

	st.clock.set(st.start.Add(KeptAssignmentUrgency))

	if err := successor.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("the successor's reconcile: %v", err)
	}

	if open := st.openLeases(t); open != 2 {
		t.Fatalf("a successor holds %d small runners at the kept assignment's two minutes; want the one "+
			"bought for it", open)
	}
}

// NEITHER A SEALED DEPLOYMENT NOR A DRAINING LISTENER BUYS OUT OF TURN: the seal refuses
// the allocator's escrow, and a drain takes no new work, and the listener carries on.
func TestASealOrADrainRefusesAKeptAssignmentsPurchase(t *testing.T) {
	t.Parallel()

	for _, how := range []string{"sealed", "draining"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()

			st := stageKept(t, 4, false)

			switch how {
			case "sealed":
				if _, err := st.db.Seal(t.Context(), state.SealRequest{
					Provenance: state.ProvenanceOperator, Reason: "draining", Actor: "ops",
				}); err != nil {
					t.Fatalf("Seal: %v", err)
				}
			case "draining":
				st.small.mu.Lock()
				st.small.draining = true
				st.small.mu.Unlock()
			}

			st.clock.set(st.start.Add(KeptAssignmentUrgency))

			if err := st.small.reconcilePool(t.Context(), 2); err != nil {
				t.Fatalf("a %s reconcile returned %v", how, err)
			}

			if open := st.openLeases(t); open != 1 || st.timings.outOfTurn != 0 {
				t.Fatalf("a %s tier holds %d small runners and bought %d out of turn", how, open,
					st.timings.outOfTurn)
			}
		})
	}
}

// AN OFFER'S ASSIGNMENT IS NOT KEPT: billet acquired it against escrow it holds, which
// GHES's protocol does, and only GitHub.com's direct assignment is owed a runner billet
// never bought. Each half of the rule refuses on its own.
func TestOnlyADirectAssignmentIsKept(t *testing.T) {
	t.Parallel()

	st := stageKept(t, 4, false)

	if err := st.small.keepAssignments(t.Context(), []resolvedJob{
		{protocolID: 41, job: dispatch.Job{RequestID: -41, JobID: "offered-wire"}},
		{protocolID: 0, job: dispatch.Job{RequestID: 41, JobID: "offered-identity"}},
	}); err != nil {
		t.Fatalf("keepAssignments: %v", err)
	}

	if got := st.keptJobs(t); !slices.Equal(got, []string{"J-kept"}) {
		t.Fatalf("the ledger keeps %v; want only J-kept", got)
	}
}

// A JOB ID A RECORD CANNOT CARRY IS NOT KEPT AND STOPS NOTHING: a row only decides a
// turn, and a message refused for it would be redelivered and refused for ever.
func TestAJobIDARecordCannotCarryIsSkipped(t *testing.T) {
	t.Parallel()

	st := stageKept(t, 4, false)

	if err := st.small.handle(t.Context(), &Message{MessageID: 3, Statistics: &Statistics{TotalAssignedJobs: 3},
		Assigned: []dispatch.Job{{JobID: "a job id with spaces"}}}); err != nil {
		t.Fatalf("a job id a record cannot carry failed its message: %v", err)
	}

	if got := st.keptJobs(t); !slices.Equal(got, []string{"J-kept"}) {
		t.Fatalf("the ledger keeps %v; want J-kept alone", got)
	}
}

// THE LOOP IS WOKEN WHEN A KEPT ASSIGNMENT TURNS URGENT, by the reconciliation that
// found it not urgent yet, so its purchase does not wait for the next poll; on the
// wall clock, in a bubble.
func TestTheLoopWakesWhenAKeptAssignmentTurnsUrgent(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st := stageKept(t, 4, true)

		for len(st.small.loopWake) > 0 {
			<-st.small.loopWake
		}

		if err := st.small.reconcilePool(t.Context(), 2); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		defer st.small.stopKeptWake()

		time.Sleep(KeptAssignmentUrgency - time.Second)
		synctest.Wait()

		if len(st.small.loopWake) != 0 {
			t.Fatal("the loop was woken before the kept assignment was urgent")
		}

		time.Sleep(time.Second)
		synctest.Wait()

		if len(st.small.loopWake) != 1 {
			t.Fatal("the loop was not woken when the kept assignment turned urgent")
		}
	})
}

// A RETIREMENT THAT LEAVES AN ALREADY URGENT ASSIGNMENT UNCOVERED WAKES THE LOOP AT
// ONCE, which no timer would, since its two minutes are past (Codex review, 2026-12-02).
// Only one the pass had published as covered: one it already published as owed it
// already tried to buy for, and waking for it would spin on a refusal that persists;
// and a failed purchase's refresh wakes nothing.
func TestARetirementThatUncoversAnUrgentAssignmentWakesTheLoop(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st := stageKept(t, 4, true)
		defer st.small.stopKeptWake()

		time.Sleep(KeptAssignmentUrgency + time.Minute)
		synctest.Wait()

		for len(st.small.loopWake) > 0 {
			<-st.small.loopWake
		}

		// AS THE PASS PUBLISHED IT, an idle runner covering the kept assignment.
		covered := keptCover{known: true, desired: 2, active: 2, claimed: 1, busy: 1}

		st.small.refreshKept(t.Context(), covered, false)

		if len(st.small.loopWake) != 0 {
			t.Fatal("a failed purchase's refresh woke the loop")
		}

		uncovered := keptCover{known: true, desired: 2, active: 1, claimed: 1, busy: 1}
		st.small.refreshKept(t.Context(), uncovered, true)

		if len(st.small.loopWake) != 0 {
			t.Fatal("a refresh woke the loop for an assignment the pass had already published as owed")
		}

		st.small.refreshKept(t.Context(), covered, true)

		if len(st.small.loopWake) != 1 {
			t.Fatal("a retirement that left an urgent assignment uncovered did not wake the loop")
		}
	})
}

// A KEPT ASSIGNMENT IS IN THE LEDGER BEFORE ITS MESSAGE IS ACKNOWLEDGED, and a message
// whose assignments cannot be kept is not acknowledged at all: acknowledged first, a
// crash between the two would leave a debt GitHub never repeats and billet never knew
// (Opus review, 2026-12-02).
func TestAKeptAssignmentIsWrittenBeforeItsMessageIsAcknowledged(t *testing.T) {
	t.Parallel()

	st := stageKept(t, 4, false)

	var (
		acked int
		seen  []alloc.KeptAssignment
		read  error
	)

	listener := NewListener(st.a, keptLarge, &fakeSession{onDelete: func(int64) error {
		acked++
		seen, read = st.a.KeptAssignments(t.Context(), alloc.KeptSet{ScaleSetID: int64(keptSets[keptLarge])})

		return nil
	}}, append(st.server.listenerOpts(nil), WithScaleSetID(keptSets[keptLarge]))...)

	if err := listener.handle(t.Context(), &Message{MessageID: 7, Statistics: &Statistics{TotalAssignedJobs: 1},
		Assigned: []dispatch.Job{{JobID: "J-acked", RunID: 30}}}); err != nil {
		t.Fatalf("handle the assignment: %v", err)
	}

	if acked != 1 || read != nil || !slices.ContainsFunc(seen, func(r alloc.KeptAssignment) bool {
		return r.JobID == "J-acked"
	}) {
		t.Fatalf("acknowledged %d time(s) with the ledger holding %+v (%v); want the row there at the "+
			"acknowledgement", acked, seen, read)
	}

	// THE KEEP FAILS: nothing is acknowledged.
	if err := st.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DROP TABLE kept_assignments`)

		return err
	}); err != nil {
		t.Fatalf("drop the kept assignments: %v", err)
	}

	if err := listener.handle(t.Context(), &Message{MessageID: 8, Statistics: &Statistics{TotalAssignedJobs: 2},
		Assigned: []dispatch.Job{{JobID: "J-unkept", RunID: 31}}}); err == nil {
		t.Fatal("a message whose assignment could not be kept was handled without an error")
	}

	if acked != 1 {
		t.Fatalf("acknowledged %d time(s); want the message whose assignment could not be kept left "+
			"unacknowledged", acked)
	}
}

// A TIER THAT KEEPS NOTHING READS NOTHING OF WHAT COVERS IT: a reconciliation runs before
// every poll, and the read up to three times a pass, on a tier with no kept rows,
// slowed every listener-heavy replay by 26 to 36% in the race suite (2026-12-02). One
// with a row reads it.
func TestATierThatKeepsNothingReadsNoCover(t *testing.T) {
	t.Parallel()

	st := stageKept(t, 4, false)

	if err := st.large.reconcilePool(t.Context(), 1); err != nil {
		t.Fatalf("reconcile the large tier: %v", err)
	}

	if !st.large.kept.loaded || len(st.large.kept.rows) != 0 || st.large.kept.coverReads != 0 {
		t.Fatalf("a tier keeping nothing (loaded %v, %d rows) read its cover %d time(s); want none",
			st.large.kept.loaded, len(st.large.kept.rows), st.large.kept.coverReads)
	}

	if err := st.small.reconcilePool(t.Context(), 2); err != nil {
		t.Fatalf("reconcile the small tier: %v", err)
	}

	if len(st.small.kept.rows) == 0 || st.small.kept.coverReads == 0 {
		t.Fatalf("a tier keeping %d row(s) read its cover %d time(s); want it read",
			len(st.small.kept.rows), st.small.kept.coverReads)
	}
}

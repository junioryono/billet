// Package replay drives a trace of job arrivals through the real control plane,
// node wire, node runtime and simulated backend at compressed time, and reads
// what billet recorded about each job back out of the ledger.
//
// It exists so a scheduling change can be asked what it does to a workload:
// under this week of arrivals, where did placement put each job, how long did
// jobs queue, and how did two policies differ. `scripts/gates/test.sh` proves invariants on
// single leases and the end-to-end suite proves the wire and the runtime; neither
// runs a thousand jobs through the placer, because every other backend needs a
// guest per job.
//
// THE ALLOCATOR, THE LISTENER, THE PLACER AND THE NODE ARE THE REAL ONES, or the
// harness would measure a model of billet rather than billet. What is scripted
// is GitHub, through internal/fakeactions, and what is steered is time: one
// Clock the allocator and the simulated provider read, moved only between
// events, so a replay is deterministic and a modelled hour costs no wall time.
//
// IT IS A TEST-SIDE CONSUMER AND STAYS ONE. It needs a *testing.T, no production
// code imports it, and boundary_test.go proves that over the module's import
// graph, as the simulated backend and the fake Actions service prove theirs.
package replay

import (
	"log/slog"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/server"
)

// Options vary a replay beyond its fleet and trace.
type Options struct {
	// Log receives billet's own diagnostics. Nil writes them to the test log.
	Log *slog.Logger
	// SettleWithin bounds, in wall time, how long billet may take to settle
	// after one event before the replay is declared stuck. Zero means a minute.
	SettleWithin time.Duration
	// DirectAssignment replays GitHub.com's protocol rather than the offer and
	// acquisition GHES keeps: each job is assigned to its tier's scale set as
	// JobAssigned with runnerRequestId 0 as soon as the set advertises room
	// for it, nothing is offered or acquired, and an assignment billet cannot
	// back waits at GitHub for the next runner the tier starts (#140).
	DirectAssignment bool
	// Until is the replay's horizon: no event after it is delivered, and a job
	// that arrived by it and had not started is reported as still queued, with
	// its wait kept out of every percentile. Zero replays every event.
	Until time.Time
	// AfterRun is handed the replayed deployment's allocator after the last
	// event and before its ledger closes, so a test can read the ledger as an
	// operator would (billet jobs export).
	AfterRun func(*alloc.Allocator)
	// BackgroundLaunches replays with launches running beside the listener's loop, as
	// a deployment does. A replay otherwise waits for each one: it delivers one event
	// at a time to quiescence, and a listener parked on its poll with a launch out is
	// not quiet, so with this on two runs are not comparable, and only what a run did
	// not lose can be asserted.
	BackgroundLaunches bool
	// PickupDeadline models GitHub.com's pickup deadline under DirectAssignment, as
	// measured (docs/reference/records/assignment-protocol.md): an assignment no
	// runner has taken within it is cancelled and the job assigned again under a new
	// job id, twice, and its third assignment kept (U4); and a runner takes the oldest
	// assignment waiting rather than its launch's own (U8). A runner is minted when its
	// launch begins, so one must be minted the fleet's boot and pairingAllowance before
	// the deadline to be given the assignment. Zero models no deadline.
	PickupDeadline time.Duration
}

// pairingAllowance is how long before an assignment's deadline a runner must have
// registered to be given it: GitHub took a median 37 s from a runner's registration
// to giving it a job on the reference deployment's week to 2026-11-30 (#950).
const pairingAllowance = 37 * time.Second

func (o Options) settleWithin() time.Duration {
	if o.SettleWithin > 0 {
		return o.SettleWithin
	}

	return time.Minute
}

// Run replays a trace against a fleet and reports what the ledger recorded.
//
// ONE EVENT AT A TIME, TO QUIESCENCE. Every arrival, start and completion is
// delivered alone, and the next is not delivered until every listener is parked
// on an empty queue with its escrow settled. Placement happens at escrow, so two
// events in flight at once would let goroutine order decide which host a job
// lands on, and a replay whose placements vary between runs cannot compare two
// policies. Determinism is the property; the seed only shapes a synthetic trace.
func Run(t *testing.T, fleet Fleet, trace Trace, opts Options) *Report {
	t.Helper()

	if err := trace.Validate(); err != nil {
		t.Fatalf("replay: the trace is not replayable: %v", err)
	}

	if err := fleet.validate(trace); err != nil {
		t.Fatalf("replay: the fleet cannot carry the trace: %v", err)
	}

	log := opts.Log
	if log == nil {
		log = testLogger(t)
	}

	tiers := fleet.tiers(trace)

	// Started a minute before the first arrival, so every discovery escrow is
	// dated before any job and the ledger reads in order. A POOL'S FLOOR IS JOINED
	// BEFORE IT, as a deployment that has been running keeps it: the pool orders one
	// floor host a step, each joining a lead time later.
	clock := NewClock(trace.Arrivals[0].At.Add(-time.Minute - fleet.Pool.warmup()))

	actions := newPlane(t, clock, fleet, trace)
	actions.direct = opts.DirectAssignment
	actions.backgroundLaunches = opts.BackgroundLaunches

	// A LISTENER WAKES WHEN A KEPT ASSIGNMENT TURNS URGENT, deadline or none, as billet's
	// own timer wakes it.
	if opts.DirectAssignment {
		actions.wakeAfter = server.KeptAssignmentUrgency
	}

	if opts.PickupDeadline > 0 {
		if !opts.DirectAssignment {
			t.Fatalf("replay: a pickup deadline is GitHub.com's, and needs DirectAssignment")
		}

		lead := fleet.boot() + pairingAllowance
		if opts.PickupDeadline <= lead {
			t.Fatalf("replay: a pickup deadline of %s leaves no time past the %s boot and pairing",
				opts.PickupDeadline, lead)
		}

		actions.deadline, actions.lead, actions.pairing = opts.PickupDeadline, lead, pairingAllowance
	}

	st := buildStack(t, log, fleet, tiers, clock, actions)
	stop := st.run(t)

	settle := func(what string) {
		t.Helper()

		timer := time.NewTimer(opts.settleWithin())
		defer timer.Stop()

		// The watcher ends with the wait it bounds. Left selecting on the timer
		// alone it would outlive every settle until the test ended: thousands of
		// goroutines over one replay.
		deadline := make(chan struct{})
		settled := make(chan struct{})

		defer close(settled)

		go func() {
			select {
			case <-timer.C:
				close(deadline)
			case <-t.Context().Done():
				close(deadline)
			case <-settled:
			}
		}()

		if err := actions.AwaitIdle(deadline); err != nil {
			t.Fatalf("replay: after %s: %v", what, err)
		}
	}

	// EVERY SESSION IS OPEN BEFORE ARRIVALS. Discovery may already have yielded;
	// catalogue entries need no permanent lease to participate in the replay.
	settle("startup")

	for i := range trace.Arrivals {
		a := &trace.Arrivals[i]
		actions.schedule(event{at: a.At, kind: eventArrival, seq: a.Seq})
	}

	// THE POOL STEPS FROM THE START, so its floor is ordered before the first job, and
	// at its interval after that, in simulated time.
	var hosts *poolDriver
	// lastActivity is the latest event the trace delivered, a pool step aside, from the
	// replay's first instant.
	lastActivity := clock.Now()
	if fleet.Pool != nil {
		hosts = newPoolDriver(t, fleet, trace, tiers, st, clock)
		actions.schedule(event{at: clock.Now(), kind: eventPoolTick})
	}

	// AN EMPTY EVENT LIST IS NOT THE END WITH LAUNCHES BESIDE THE LOOP. A job's start is
	// scheduled when its runner registers, which is during its launch, so with the last
	// launch still out there is nothing left to deliver and the job is not done. Waited
	// for and bounded: a job that is really lost runs this out, and the report names it.
	var awaitingLaunches time.Time

	for {
		ev, ok := actions.next()
		if !ok || (!opts.Until.IsZero() && ev.at.After(opts.Until)) {
			// PAST THE HORIZON NOTHING MORE IS DELIVERED, launches out or not.
			if ok || !opts.BackgroundLaunches || actions.everyJobCompleted() {
				break
			}

			if awaitingLaunches.IsZero() {
				awaitingLaunches = time.Now()
			}
			if time.Since(awaitingLaunches) > opts.settleWithin() {
				break
			}

			pause := time.NewTimer(5 * time.Millisecond)

			select {
			case <-t.Context().Done():
				pause.Stop()
				t.Fatalf("replay: stopped waiting for launches: %v", t.Context().Err())
			case <-pause.C:
			}
		} else {
			awaitingLaunches = time.Time{}

			clock.Step(ev.at)
			switch ev.kind {
			case eventPoolTick:
				// EVERY TIER POLLS AT A POOL STEP, as a live listener's long poll answers
				// at least every minute: a quiet replay delivers nothing to a tier, and the
				// pool reads only a report its tier wrote within five minutes.
				for _, label := range actions.order {
					actions.nudge(label)
					settle("a poll for " + label + " at a pool step")
				}
				for _, due := range hosts.step(t.Context(), ev.at) {
					actions.schedule(event{at: due.at, kind: eventPoolReady})
				}
				settle(describe(ev))
				if hosts.ticksOn(actions, ev.at, lastActivity) {
					actions.schedule(event{at: ev.at.Add(fleet.Pool.interval()), kind: eventPoolTick})
				}
			case eventPoolReady:
				hosts.observe(t.Context())
				settle(describe(ev))
			default:
				lastActivity = ev.at
				actions.deliver(ev)
				settle(describe(ev))
			}
		}

		// EVERY TIER POLLS WHEN ANY WORK WAITS, in the fleet's order, so which
		// waiting tier buys returning capacity is deterministic per trace.
		//
		// UNTIL A PASS CHANGES NOTHING. A tier whose purchase was refused on one
		// pass buys the room freed by another tier's release on a later one. One
		// pass would leave such a tier's backlog waiting, and if this was the
		// trace's last event, those jobs would never run. A pass that acquires
		// nothing and changes no advertisement is the end, so a tier that
		// declines its offer every time is not offered it forever.
		for changed := true; changed; {
			changed = false

			for _, label := range actions.order {
				if !actions.needsPoll(label) {
					continue
				}

				before := actions.standingOf(label)
				actions.nudge(label)
				settle("a poll for " + label)

				if actions.standingOf(label) != before {
					changed = true
				}
			}
		}
	}

	stop()
	st.stopNodes()

	if opts.AfterRun != nil {
		opts.AfterRun(st.alloc)
	}

	startsSent, completionsSent := actions.deliveredJobs()

	read := fleet
	if hosts != nil {
		read.Hosts = append(slices.Clone(fleet.Hosts), hosts.joinedHosts()...)
	}

	// UNDER A DEADLINE A RUNNER MAY PREDATE ITS JOB TOO: one minted too late for every
	// assignment waits idle and takes the next (plane.giveIdleLocked).
	report, err := readReport(t.Context(), st.db, read, trace, opts.DirectAssignment,
		opts.BackgroundLaunches || opts.PickupDeadline > 0,
		opts.Until, actions.waitingJobs(), startsSent)
	if err != nil {
		t.Fatalf("replay: read the ledger back: %v", err)
	}

	if hosts != nil {
		hosts.finish()
		report.Pool = &hosts.report
	}

	actions.mu.Lock()
	report.DeclinedThenRun = actions.declinedThenRun
	report.Declined = maps.Clone(actions.declined)
	report.DeadlinesMissed = actions.deadlinesMissed
	report.MissedPerJob = maps.Clone(actions.missed)
	report.PickupDeadline = opts.PickupDeadline
	actions.mu.Unlock()

	report.noteLostCompletions(completionsSent)

	st.closeDB()

	return report
}

func describe(ev event) string {
	switch ev.kind {
	case eventArrival:
		return "the arrival of job " + itoa(ev.seq)
	case eventStarted:
		return "the start of job " + itoa(ev.seq)
	case eventCompleted:
		return "the completion of job " + itoa(ev.seq)
	case eventDeadline:
		return "the pickup deadline of job " + itoa(ev.seq)
	case eventWake:
		return "a wake for job " + itoa(ev.seq)
	case eventPoolTick:
		return "a pool step at " + ev.at.Format(time.RFC3339)
	case eventPoolReady:
		return "a pool host ready at " + ev.at.Format(time.RFC3339)
	default:
		return "an event"
	}
}

// testLogger writes billet's diagnostics into the test log, where they appear
// only for a failing test.
func testLogger(t *testing.T) *slog.Logger {
	t.Helper()

	return slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Logf("%s", p)

	return len(p), nil
}

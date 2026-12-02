package replay

import (
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// oneSmallHost is a host with room for one 4 vCPU job under a ceiling that advertises
// four: GitHub assigns the tier four jobs, and billet can run one.
func oneSmallHost() Fleet {
	return Fleet{
		Hosts:     []Host{{Name: "small", VCPU: 4, Memory: 16 * config.GiB}},
		Tiers:     []TierShape{{Label: "billet-4vcpu", VCPU: 4, Memory: 8 * config.GiB}},
		MaxVCPU:   16,
		MaxMemory: 64 * config.GiB,
		Placement: config.PlacementPack,
	}
}

// smallJob is one job of oneSmallHost's tier, in a run of its own.
func smallJob(seq int64, at time.Time, d time.Duration) Arrival {
	return Arrival{Seq: seq, At: at, Tier: "billet-4vcpu", Owner: DefaultOwner, Repository: "app",
		WorkflowRef: "ci.yml", RunID: 10 + seq, Duration: Duration(d)}
}

// AN ASSIGNMENT NO RUNNER TAKES BY ITS DEADLINE IS CANCELLED AND ASSIGNED AGAIN UNDER A
// NEW JOB ID, as GitHub.com does (assignment-protocol.md U4 and C1), and the job still
// runs once room comes: the reassignment is recorded under the trace's job, nothing is
// lost, and a job that waits twenty minutes for room misses two deadlines, its third
// assignment kept until a runner takes it (U4).
func TestAnAssignmentPastItsDeadlineIsAssignedAgainAndStillRuns(t *testing.T) {
	start := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	trace := Trace{Arrivals: []Arrival{
		smallJob(1, start, 20*time.Minute), smallJob(2, start.Add(time.Second), time.Minute),
	}}

	report := Run(t, oneSmallHost(), trace, Options{DirectAssignment: true, PickupDeadline: 5 * time.Minute})
	keep(t, "pickup-deadline", report)

	if len(report.Missing) != 0 || len(report.Unstarted) != 0 || len(report.Unfinished) != 0 ||
		len(report.LostStarts) != 0 || len(report.LostCompletions) != 0 {
		t.Fatalf("missing %v, unstarted %v, unfinished %v, lost starts %v, lost completions %v", report.Missing,
			report.Unstarted, report.Unfinished, report.LostStarts, report.LostCompletions)
	}

	if len(report.Records) != 2 {
		t.Fatalf("recorded %d jobs for a trace of 2", len(report.Records))
	}

	// TWO DEADLINES, THEN THE THIRD ASSIGNMENT IS KEPT, though four would fit in the
	// twenty minutes the second job waits.
	if got := report.MissedPerJob[2]; got != cancelledAtMost {
		t.Fatalf("the job that waited twenty minutes missed %d deadlines; want %d (all: %v)", got,
			cancelledAtMost, report.MissedPerJob)
	}

	if report.MissedPerJob[1] != 0 || report.DeadlinesMissed != cancelledAtMost {
		t.Fatalf("deadlines missed %d, per job %v; want only the second job's", report.DeadlinesMissed,
			report.MissedPerJob)
	}

	second := recordOf(t, report, 2)
	if second.StartedAt.Before(start.Add(20 * time.Minute)) {
		t.Fatalf("the second job started at %s, before the first freed its host", second.StartedAt)
	}
}

// streamAgainstAWideWaiter is one 8 vCPU host and a stream of small jobs that keeps it
// busy for an hour, a 2 vCPU job every 30 seconds each running two minutes, with one
// whole-host job arriving ten seconds in.
func streamAgainstAWideWaiter() (Fleet, Trace, time.Time) {
	fleet := Fleet{
		Hosts: []Host{{Name: "one", VCPU: 8, Memory: 32 * config.GiB}},
		Tiers: []TierShape{
			{Label: "billet-2vcpu", VCPU: 2, Memory: 4 * config.GiB},
			{Label: "billet-8vcpu", VCPU: 8, Memory: 16 * config.GiB},
		},
		MaxVCPU:   16,
		MaxMemory: 64 * config.GiB,
		Placement: config.PlacementPack,
	}

	start := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)

	var arrivals []Arrival

	add := func(at time.Duration, tier string, d time.Duration) {
		seq := int64(len(arrivals) + 1)
		arrivals = append(arrivals, Arrival{Seq: seq, At: start.Add(at), Tier: tier, Owner: DefaultOwner,
			Repository: "app", WorkflowRef: "ci.yml", RunID: 100 + seq, Duration: Duration(d)})
	}

	for i := range 120 {
		at := time.Duration(i) * 30 * time.Second
		add(at, "billet-2vcpu", 2*time.Minute)

		if i == 0 {
			add(10*time.Second, "billet-8vcpu", 5*time.Minute)
		}
	}

	return fleet, Trace{Arrivals: arrivals}, start
}

// A STREAM OF URGENT SMALL ASSIGNMENTS DOES NOT STARVE A WIDE WAITER (#950, Opus review
// 2026-12-02). Each small job's assignment turns urgent at two minutes and would buy
// ahead of the order, so a host the small jobs keep busy would never empty for the
// whole-host job; but an urgent assignment goes past only a waiter whose own debt is
// younger, and the wide job's is the oldest from the start. So the wide job runs once
// the room the order holds for it is whole, and its wait is bounded by about one small
// job's run and a pickup cycle, not by the stream.
func TestAStreamOfUrgentAssignmentsDoesNotStarveAWideWaiter(t *testing.T) {
	fleet, trace, start := streamAgainstAWideWaiter()

	report := Run(t, fleet, trace, Options{DirectAssignment: true, PickupDeadline: 5 * time.Minute,
		Log: discardLogger()})
	keep(t, "stream-against-a-wide-waiter", report)

	if len(report.Records) != len(trace.Arrivals) || len(report.Violations) != 0 {
		t.Fatalf("recorded %d of %d jobs, violations %v", len(report.Records), len(trace.Arrivals),
			report.Violations)
	}

	wide := recordOf(t, report, 2)
	if waited := wide.StartedAt.Sub(start.Add(10 * time.Second)); waited > wideWaiterBound {
		t.Fatalf("the wide job waited %s behind the stream; want at most %s", waited, wideWaiterBound)
	}
}

// wideWaiterBound is how long the stream may hold the wide job: one pickup cycle. It
// waited 2m50s (2026-12-02): the two minutes the small jobs already running took to
// end, and the boot. Without the oldest debt first it waited 1h18m50s, the whole stream
// and its backlog.
const wideWaiterBound = 5 * time.Minute

// recordOf is the started record of one trace job, or a failure: a record with no start
// would pass any bound on when it started.
func recordOf(t *testing.T, report *Report, seq int64) Record {
	t.Helper()

	for _, r := range report.Records {
		if r.Seq == seq {
			if r.StartedAt.IsZero() {
				t.Fatalf("job %d has a record and never started", seq)
			}

			return r
		}
	}

	t.Fatalf("job %d has no record", seq)

	return Record{}
}

// WITH NO DEADLINE MODELLED NOTHING IS CANCELLED, so every replay recorded before #950
// still reproduces.
func TestNoDeadlineIsModelledUnlessAsked(t *testing.T) {
	start := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	trace := Trace{Arrivals: []Arrival{
		smallJob(1, start, 20*time.Minute), smallJob(2, start.Add(time.Second), time.Minute),
	}}

	report := Run(t, oneSmallHost(), trace, Options{DirectAssignment: true})

	if report.DeadlinesMissed != 0 || len(report.Records) != 2 {
		t.Fatalf("with no deadline, %d deadlines were missed and %d of 2 jobs recorded", report.DeadlinesMissed,
			len(report.Records))
	}
}

// A KEPT ASSIGNMENT IS TAKEN BEFORE ITS DEADLINE THOUGH THE ORDER HOLDS ITS ROOM (#950).
// Under fair a wide tier waiting for a whole host holds the room a small job could use,
// for as long as the small job running there lasts; the small tier's next assignment
// buys a runner ahead of the order once it has waited KeptAssignmentUrgency, and starts
// before GitHub's deadline takes it back, where before #950 it was cancelled and
// assigned again for half an hour.
func TestAKeptAssignmentIsTakenBeforeItsDeadlineWhileTheOrderHoldsItsRoom(t *testing.T) {
	fleet := Fleet{
		Hosts: []Host{{Name: "one", VCPU: 8, Memory: 32 * config.GiB}},
		Tiers: []TierShape{
			{Label: "billet-2vcpu", VCPU: 2, Memory: 4 * config.GiB},
			{Label: "billet-8vcpu", VCPU: 8, Memory: 16 * config.GiB},
		},
		MaxVCPU:   16,
		MaxMemory: 64 * config.GiB,
		Placement: config.PlacementPack,
	}

	start := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	job := func(seq int64, at time.Duration, tier string, d time.Duration) Arrival {
		return Arrival{Seq: seq, At: start.Add(at), Tier: tier, Owner: DefaultOwner, Repository: "app",
			WorkflowRef: "ci.yml", RunID: 10 + seq, Duration: Duration(d)}
	}

	// THE WIDE TIER HAS A SECOND JOB, so its demand never falls to none at its first
	// job's own deadline: a waiter whose only assignment GitHub cancels and assigns again
	// is released for that instant, and the small job would then go by turn anyway.
	trace := Trace{Arrivals: []Arrival{
		job(1, 0, "billet-2vcpu", 30*time.Minute),
		job(2, 10*time.Second, "billet-8vcpu", 5*time.Minute),
		job(3, 20*time.Second, "billet-2vcpu", 3*time.Minute),
		job(4, 2*time.Minute, "billet-8vcpu", 5*time.Minute),
	}}

	report := Run(t, fleet, trace, Options{DirectAssignment: true, PickupDeadline: 5 * time.Minute})
	keep(t, "kept-assignment", report)

	if len(report.Records) != 4 || len(report.Violations) != 0 {
		t.Fatalf("recorded %d of 4 jobs, violations %v", len(report.Records), report.Violations)
	}

	if report.MissedPerJob[3] != 0 {
		t.Fatalf("the small job behind the wide waiter missed %d deadlines; want it taken before its first",
			report.MissedPerJob[3])
	}

	if small := recordOf(t, report, 3); small.StartedAt.After(start.Add(20*time.Second + 5*time.Minute)) {
		t.Fatalf("the small job started at %s, after its pickup deadline", small.StartedAt)
	}
}

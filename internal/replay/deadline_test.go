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
// lost, and a job that waits twenty minutes for room misses four deadlines.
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

	// FOUR DEADLINES FIT IN THE TWENTY MINUTES THE SECOND JOB WAITS, at 5m less the
	// pairing allowance each: one more or fewer is the model counting wrong.
	if got := report.MissedPerJob[2]; got != 4 {
		t.Fatalf("the job that waited twenty minutes missed %d deadlines; want 4 (all: %v)", got,
			report.MissedPerJob)
	}

	if report.MissedPerJob[1] != 0 || report.DeadlinesMissed != 4 {
		t.Fatalf("deadlines missed %d, per job %v; want only the second job's four", report.DeadlinesMissed,
			report.MissedPerJob)
	}

	for _, r := range report.Records {
		if r.Seq == 2 && r.StartedAt.Before(start.Add(20*time.Minute)) {
			t.Fatalf("the second job started at %s, before the first freed its host", r.StartedAt)
		}
	}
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

	for _, r := range report.Records {
		if r.Seq == 3 && r.StartedAt.After(start.Add(20*time.Second+5*time.Minute)) {
			t.Fatalf("the small job started at %s, after its pickup deadline", r.StartedAt)
		}
	}
}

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

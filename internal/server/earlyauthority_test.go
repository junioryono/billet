package server

import (
	"context"
	"errors"
	"testing"
)

const earlyLease = "lease-early"

// earlyRun is GitHub's record of a pull request's run in acme/api.
func earlyRun() WorkflowRun {
	return WorkflowRun{ID: 31, Event: "pull_request", HeadBranch: "feature", Repository: "acme/api",
		HeadRepository: "acme/api", PullRequests: []RunPullRequest{{Number: 7, Base: "release"}}}
}

// earlyJobs is the run's jobs, this lease's runner's running.
func earlyJobs() map[string]RunJobState {
	return map[string]RunJobState{"billet-" + earlyLease: {JobID: 9, Status: "in_progress"},
		"billet-other": {JobID: 10, Status: "in_progress"}}
}

// decideEarly is the early answer's refs, or "unbound".
func decideEarly(run WorkflowRun, jobs map[string]RunJobState) string {
	a := DecideEarlyCacheAuthority(earlyLease, "billet-"+earlyLease, 31, jobs, run, "acme", "api", "main")
	if !a.Proven {
		return "unbound"
	}

	return a.Ref + " " + a.BaseRef
}

// AN EARLY ANSWER IS PROVED BY GITHUB'S RECORD, READS ONLY: the lease's own runner
// must be running a job of the run, in the tier's repository, not a fork's, and the
// refs are the run's own record's.
func TestAnEarlyAuthorityIsProvedByTheRunsRecordForReadsOnly(t *testing.T) {
	t.Parallel()

	a := DecideEarlyCacheAuthority(earlyLease, "billet-"+earlyLease, 31, earlyJobs(), earlyRun(),
		"acme", "api", "main")
	if !a.Proven || !a.Provisional || a.WriteOwnRef || a.PublishDefault {
		t.Fatalf("proven %v, provisional %v, write %v, publish %v: want proven, provisional and no write",
			a.Proven, a.Provisional, a.WriteOwnRef, a.PublishDefault)
	}
	if a.Ref != "refs/pull/7/merge" || a.BaseRef != "refs/heads/release" || a.DefaultRef != "refs/heads/main" ||
		a.JobID != "github-job-9" || a.LeaseID != earlyLease || a.Owner != "acme" || a.Repository != "api" {
		t.Fatalf("answered %+v", a)
	}

	for _, tc := range []struct {
		name string
		run  func(*WorkflowRun)
		jobs func(map[string]RunJobState)
		want string
	}{
		{name: "a push to the default branch reads it", run: func(r *WorkflowRun) {
			r.Event, r.PullRequests, r.HeadBranch = "push", nil, "main"
		}, want: "refs/heads/main "},
		// A TAG'S PUSH RECORDS THE TAG'S NAME AS ITS HEAD BRANCH, so a push to any
		// other branch waits for JobStarted, whose workflow ref tells them apart.
		{name: "a push to another branch, or a tag of its name", run: func(r *WorkflowRun) {
			r.Event, r.PullRequests, r.HeadBranch = "push", nil, "release"
		}, want: "unbound"},
		{name: "a pull_request_target reads the default branch", run: func(r *WorkflowRun) {
			r.Event = "pull_request_target"
		}, want: "refs/heads/main "},
		{name: "a fork's pull request", run: func(r *WorkflowRun) { r.HeadRepository = "someone/api" },
			want: "unbound"},
		{name: "another repository's run", run: func(r *WorkflowRun) {
			r.Repository, r.HeadRepository = "acme/web", "acme/web"
		}, want: "unbound"},
		{name: "another run's record", run: func(r *WorkflowRun) { r.ID = 32 }, want: "unbound"},
		{name: "an event that proves nothing", run: func(r *WorkflowRun) { r.Event = "workflow_call" },
			want: "unbound"},
		{name: "a pull request run naming two", run: func(r *WorkflowRun) {
			r.PullRequests = append(r.PullRequests, RunPullRequest{Number: 8, Base: "main"})
		}, want: "unbound"},
		{name: "a push with no branch", run: func(r *WorkflowRun) {
			r.Event, r.PullRequests, r.HeadBranch = "push", nil, ""
		}, want: "unbound"},
		{name: "no job of this lease's runner", jobs: func(j map[string]RunJobState) {
			delete(j, "billet-"+earlyLease)
		}, want: "unbound"},
		{name: "this lease's runner's job not running yet", jobs: func(j map[string]RunJobState) {
			j["billet-"+earlyLease] = RunJobState{JobID: 9, Status: "queued"}
		}, want: "unbound"},
		{name: "this lease's runner's job finished", jobs: func(j map[string]RunJobState) {
			j["billet-"+earlyLease] = RunJobState{JobID: 9, Status: "completed"}
		}, want: "unbound"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			run, jobs := earlyRun(), earlyJobs()
			if tc.run != nil {
				tc.run(&run)
			}
			if tc.jobs != nil {
				tc.jobs(jobs)
			}
			if got := decideEarly(run, jobs); got != tc.want {
				t.Fatalf("answered %q, want %q", got, tc.want)
			}
		})
	}
}

// earlyRecords is GitHub's record, counting what was read.
type earlyRecords struct {
	jobs     map[string]RunJobState
	run      WorkflowRun
	jobsErr  error
	jobReads int
	runReads int
}

func (e *earlyRecords) RunnerStates(context.Context, string, string, int64) (map[string]RunJobState, error) {
	e.jobReads++

	return e.jobs, e.jobsErr
}

func (e *earlyRecords) WorkflowRun(context.Context, string, string, int64) (WorkflowRun, error) {
	e.runReads++

	return e.run, nil
}

func (e *earlyRecords) DefaultBranch(context.Context, string, string) (string, error) {
	return "main", nil
}

// A RUN WITH NO JOB OF THIS LEASE'S RUNNER COSTS ONE READ: the run itself is read
// only once its jobs name the runner, so a guest naming another run spends little.
func TestARunNotNamingTheRunnerCostsOneRead(t *testing.T) {
	t.Parallel()

	records := &earlyRecords{jobs: map[string]RunJobState{"billet-other": {JobID: 10, Status: "in_progress"}},
		run: earlyRun()}
	a, err := EarlyCacheAuthority(t.Context(), records, records, earlyLease, "billet-"+earlyLease, 31,
		"acme", "api")
	if err != nil || a.Proven || a.JobID != "" || records.jobReads != 1 || records.runReads != 0 {
		t.Fatalf("answered %+v, %v after %d job reads and %d run reads; want unbound after one job read",
			a, err, records.jobReads, records.runReads)
	}

	records.jobs = earlyJobs()
	if a, err = EarlyCacheAuthority(t.Context(), records, records, earlyLease, "billet-"+earlyLease, 31,
		"acme", "api"); err != nil || !a.Provisional {
		t.Fatalf("with the runner named: %+v, %v", a, err)
	}

	records.jobsErr = errors.New("throttled")
	if a, err = EarlyCacheAuthority(t.Context(), records, records, earlyLease, "billet-"+earlyLease, 31,
		"acme", "api"); err == nil || a.Proven || a.JobID != "" {
		t.Fatalf("a failed read answered %+v, %v; want unbound with the error", a, err)
	}
}

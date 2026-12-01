package server

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/junioryono/billet/internal/dispatch"
)

// RunRunners reads which runner each job of a run is on, by the runner's name,
// and the job's own status. internal/scaleset implements it over the App client.
type RunRunners interface {
	RunnerStates(ctx context.Context, owner, repository string, runID int64) (map[string]RunJobState, error)
}

// RunJobState is one job of a run as GitHub records it, under its runner's name.
type RunJobState struct {
	JobID  int64
	Status string
}

// runStatusInProgress is GitHub's status for a job a runner is running.
const runStatusInProgress = "in_progress"

// DecideEarlyCacheAuthority is what a job may READ from the caches before
// GitHub's JobStarted has bound its lease (#948, ADR-013's amendment of
// 2026-11-30).
//
// THE RUN IS A HINT; GITHUB'S RECORD IS THE PROOF. The node passes the run its
// job's own Actions token names, which the guest could have written, so it only
// says where to look. The binding is proved by GitHub's record of that run: a
// job there is in progress on the runner billet minted for this lease, whose
// name nothing in the guest chooses. A guest naming another run finds no job of
// its runner there, and its lease is answered unbound, as it is today.
//
// READS ONLY, AND PROVISIONAL. The refs are the run's own record's, as
// DecideCacheAuthority reads them, with the fork and event rules unchanged; the
// workflow ref that tells a reusable workflow from the run's own, and a tag from
// a branch of its name, is JobStarted's and is not known yet, so nothing here may
// write, and a branch event is answered only on the default branch. A node keeps the answer for
// reads and asks again before a save, which the binding then decides.
func DecideEarlyCacheAuthority(
	leaseID, runnerName string, runID int64, jobs map[string]RunJobState, run WorkflowRun,
	owner, repository, defaultBranch string,
) dispatch.CacheAuthority {
	unbound := dispatch.CacheAuthority{LeaseID: leaseID}
	job, ok := jobs[runnerName]
	full := owner + "/" + repository

	switch {
	case leaseID == "" || runnerName == "" || runID <= 0 || owner == "" || repository == "",
		!ok || job.JobID <= 0 || job.Status != runStatusInProgress,
		run.ID != runID, run.Event == "", defaultBranch == "",
		!strings.EqualFold(run.Repository, full), !strings.EqualFold(run.HeadRepository, full):
		// A fork's pull request has a head repository of its own, and is never
		// proven, early or late.
		return unbound
	}

	authority := dispatch.CacheAuthority{
		LeaseID: leaseID, JobID: "github-job-" + strconv.FormatInt(job.JobID, 10), RunID: runID,
		Owner: owner, Repository: repository, Event: run.Event,
		DefaultRef: "refs/heads/" + defaultBranch, Proven: true, Provisional: true,
	}

	switch {
	case run.Event == "pull_request":
		if len(run.PullRequests) != 1 {
			return unbound
		}
		authority.Ref = "refs/pull/" + strconv.FormatInt(run.PullRequests[0].Number, 10) + "/merge"
		authority.BaseRef = "refs/heads/" + run.PullRequests[0].Base
	case branchEvents[run.Event]:
		// ONLY THE DEFAULT BRANCH. A tag's push records the tag's name as its head
		// branch, which nothing here can tell from a branch of that name; the late
		// rule tells them apart by JobStarted's workflow ref. The default branch is
		// read by every job, so a tag of its name is given nothing it would not have;
		// any other branch waits for the binding.
		if run.HeadBranch != defaultBranch {
			return unbound
		}
		authority.Ref = authority.DefaultRef
	case defaultBranchReaders[run.Event]:
		authority.Ref = authority.DefaultRef
	default:
		return unbound
	}

	return authority
}

// EarlyCacheAuthority reads GitHub's record of the run a job's token names, in
// the tier's cache repository, and decides with DecideEarlyCacheAuthority. A
// failed read is returned beside an unbound answer, which grants nothing.
func EarlyCacheAuthority(
	ctx context.Context, evidence RunEvidence, runners RunRunners, leaseID, runnerName string,
	runID int64, owner, repository string,
) (dispatch.CacheAuthority, error) {
	unbound := dispatch.CacheAuthority{LeaseID: leaseID}
	if evidence == nil || runners == nil || runID <= 0 || owner == "" || repository == "" {
		return unbound, nil
	}

	ctx, cancel := context.WithTimeout(ctx, cacheAuthorityLimit)
	defer cancel()

	// THE RUNNER FIRST: a run with no job of this lease's runner costs one read.
	jobs, err := runners.RunnerStates(ctx, owner, repository, runID)
	if err != nil {
		return unbound, fmt.Errorf("server: read the jobs of workflow run %d of %s/%s: %w",
			runID, owner, repository, err)
	}
	if job, ok := jobs[runnerName]; !ok || job.Status != runStatusInProgress {
		return unbound, nil
	}

	run, err := evidence.WorkflowRun(ctx, owner, repository, runID)
	if err != nil {
		return unbound, fmt.Errorf("server: read workflow run %d of %s/%s: %w", runID, owner, repository, err)
	}
	defaultBranch, err := evidence.DefaultBranch(ctx, owner, repository)
	if err != nil {
		return unbound, fmt.Errorf("server: read the default branch of %s/%s: %w", owner, repository, err)
	}

	return DecideEarlyCacheAuthority(leaseID, runnerName, runID, jobs, run, owner, repository, defaultBranch), nil
}

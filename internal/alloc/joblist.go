package alloc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// MaxJobListPage bounds one read of ListJobs.
const MaxJobListPage = 1000

// JobFilter narrows a list of jobs to a window of when billet was assigned
// them, [Since, Until), both required, and a tier, empty for every tier. A
// repository or a workflow is GitHub's name, compared without case, and the
// caller compares those row by row (joblist.sql says why).
type JobFilter struct {
	Tier  string
	Since time.Time
	Until time.Time
}

// JobCursor is where a list continues: the assignment time and lease of the last
// job the page before held, both or neither. The zero cursor is the newest job.
type JobCursor struct {
	QueuedAt string
	LeaseID  string
}

// Zero says the cursor is the start of the list.
func (c JobCursor) Zero() bool { return c.QueuedAt == "" }

// JobSummary is one job as a list shows it. Every empty string and zero is "not
// recorded"; QueuedAt and the other times are the ledger's stamps, verbatim.
type JobSummary struct {
	LeaseID     string
	Tier        string
	Node        string
	Repo        string
	WorkflowRef string
	JobName     string
	// GitHubRunID is the run of the job that started, zero while none is known;
	// never the run the lease was assigned, which for a pooled lease can be
	// another repository's.
	GitHubRunID int64
	RunAttempt  int64
	Result      string
	Conclusion  string
	Disruption  string
	QueuedAt    string
	AssignedAt  string
	StartedAt   string
	FinishedAt  string
	ResultAt    string
	VCPU        int64
	Memory      int64
	Caches      CacheObservation
	// Usage is the host's report, nil when none was recorded. It carries the
	// groups, the window, CPU and peak memory; nothing else is read.
	Usage *JobUsage
}

// Cursor is the cursor that continues a list after this job.
func (s *JobSummary) Cursor() JobCursor { return JobCursor{QueuedAt: s.QueuedAt, LeaseID: s.LeaseID} }

// ListJobs reads one page of the jobs billet was assigned in the filter's
// window, newest first, after the cursor, at most limit of them. Fewer than
// limit means the list is exhausted. The filter is the person's narrowing and
// never their authorisation, which the caller decides row by row.
func (a *Allocator) ListJobs(ctx context.Context, f JobFilter, after JobCursor, limit int) ([]JobSummary, error) {
	switch {
	case limit <= 0 || limit > MaxJobListPage:
		return nil, fmt.Errorf("alloc: a page of jobs holds 1 to %d, not %d", MaxJobListPage, limit)
	case f.Since.IsZero() || f.Until.IsZero():
		return nil, errors.New("alloc: a list of jobs needs both ends of its window")
	case !f.Until.After(f.Since):
		return nil, errors.New("alloc: a list of jobs needs a window that ends after it begins")
	case (after.QueuedAt == "") != (after.LeaseID == ""):
		return nil, errors.New("alloc: a cursor names both the time and the lease it continues after, or neither")
	}

	// THE LEDGER'S OWN STAMP, OR NOTHING: a cursor comes back from a caller, and a
	// time in another format compares as a string to somewhere else in the list.
	upto := ts(f.Until)
	if !after.Zero() {
		at, err := time.Parse(timestampFormat, after.QueuedAt)
		if err != nil || ts(at) != after.QueuedAt {
			return nil, errors.New("alloc: a cursor's time is not one the ledger wrote")
		}
		upto = after.QueuedAt
	}

	var out []JobSummary

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListJobSummaries(ctx, ledgerdb.ListJobSummariesParams{
			Since: ts(f.Since), Until: ts(f.Until), Upto: upto, AfterQueuedAt: after.QueuedAt,
			AfterLease: after.LeaseID, Tier: f.Tier, MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list the jobs of a window: %w", err)
		}

		out = make([]JobSummary, 0, len(rows))
		for i := range rows {
			out = append(out, jobSummaryOf(&rows[i]))
		}

		return nil
	})

	return out, err
}

func jobSummaryOf(r *ledgerdb.ListJobSummariesRow) JobSummary {
	s := JobSummary{
		LeaseID: r.LeaseID, Tier: r.Tier, Node: r.Node, Repo: r.Repo, WorkflowRef: r.WorkflowRef,
		JobName: r.JobName, GitHubRunID: r.GithubRunID, RunAttempt: r.RunAttempt, Result: r.Result,
		Conclusion: r.Conclusion, Disruption: r.Disruption, QueuedAt: r.QueuedAt, AssignedAt: r.AssignedAt,
		StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, ResultAt: r.ResultAt, VCPU: r.Vcpu, Memory: r.Memory,
		Caches: CacheObservation{
			ImageCache: ImageCache(r.ImageCache), ActionsCache: ActionsCache(r.ActionsCache),
			BuildCaches: BuildCaches{Sticky: BuildCache(r.StickyCache), Git: BuildCache(r.GitCache),
				Bazel: BuildCache(r.BazelCache), Go: BuildCache(r.GoCache), Npm: BuildCache(r.NpmCache)},
		},
	}
	if r.HasUsage == 0 {
		return s
	}

	var unmeasured []string
	if r.Unmeasured != "" {
		unmeasured = strings.Split(r.Unmeasured, ",")
	}
	s.Usage = &JobUsage{Unmeasured: unmeasured, WindowMillis: r.WindowMs, CPUUserMicros: r.CpuUserUs,
		CPUSystemMicros: r.CpuSystemUs, MemoryPeakBytes: r.MemoryPeakBytes}

	return s
}

package alloc

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// JobFact is one started job as the reports over many jobs read it. Every empty
// string and zero time is "not recorded".
type JobFact struct {
	LeaseID string
	Tier    string
	Node    string
	// Repo is owner/name. WorkflowRef is GitHub's owner/name/path@ref, and JobName
	// the name GitHub shows, with its matrix values.
	Repo        string
	WorkflowRef string
	JobName     string
	// RunID is the run that started on the runner, and RunAttempt which attempt
	// of it the job was; zero is unknown, never a first attempt.
	RunID      int64
	RunAttempt int64
	// Result is GitHub's word, Conclusion the lease's terminal phase and
	// Disruption what billet's own infrastructure did to the job.
	Result     string
	Conclusion string
	Disruption string
	// StartedAt and ResultAt are billet's clock, GitHubQueuedAt GitHub's.
	StartedAt      time.Time
	ResultAt       time.Time
	GitHubQueuedAt time.Time
	// VCPU, Memory and PriceMicrosPerHour are what the lease was charged; a zero
	// is not recorded, and a zero price is also what a host-backed lease has.
	// InstanceType is the shape it bought, empty for a host-backed lease, which
	// buys nothing.
	VCPU               int64
	Memory             int64
	PriceMicrosPerHour int64
	InstanceType       string
	// Usage is the host's report, nil when none was recorded. It carries the
	// groups, the window, CPU, peak memory, OOM kills, CPU pressure and energy;
	// disk, network and the counters are not read.
	Usage *JobUsage
}

// Duration is how long the job ran on billet's clock, from GitHub starting it to
// GitHub's result reaching billet, false when either end is missing or the two
// are out of order. The lease's own finish is later, by its teardown.
func (f *JobFact) Duration() (time.Duration, bool) {
	d, ok := between(f.StartedAt, f.ResultAt)

	return d, ok && d >= 0
}

// Succeeded says GitHub's result is the one word billet recognises as success.
func (f *JobFact) Succeeded() bool { return f.Result == ResultSucceeded }

// Attributed says the job did not succeed and billet's own lifecycle has
// something to say about it: a disruption was recorded, or its lease failed. Two
// facts, as `billet leases failures` reads them, and not a verdict that one
// caused the other.
func (f *JobFact) Attributed() bool {
	return !f.Succeeded() && (f.Disruption != "" || f.Conclusion == "failed")
}

// Workflow is the workflow file, owner/name/path, with its ref cut off, so one
// workflow on two branches is one workflow.
func (f *JobFact) Workflow() string {
	workflow, _, _ := strings.Cut(f.WorkflowRef, "@")

	return workflow
}

// Wait is the job's times as a queue wait.
func (f *JobFact) Wait() JobWait {
	return JobWait{LeaseID: f.LeaseID, Tier: f.Tier, VCPU: int(f.VCPU), QueuedAt: f.GitHubQueuedAt,
		StartedAt: f.StartedAt}
}

// JobFacts reads the jobs that started in [from, until), newest start first. The
// bool is true when the window held more than one read takes, in which case the
// oldest are the ones left out.
func (a *Allocator) JobFacts(ctx context.Context, from, until time.Time) ([]JobFact, bool, error) {
	return a.jobFacts(ctx, from, until, jobWaitsLimit)
}

func (a *Allocator) jobFacts(ctx context.Context, from, until time.Time, limit int) ([]JobFact, bool, error) {
	var out []JobFact

	partial := false

	err := a.db.View(ctx, func(q querier) error {
		// ONE PAST THE BOUND, so a window of exactly the bound is not called partial.
		rows, err := state.ReadQueries(q).ListJobFacts(ctx, ledgerdb.ListJobFactsParams{
			Since: ts(from), Until: ts(until), MaxRows: int64(limit) + 1,
		})
		if err != nil {
			return fmt.Errorf("alloc: list the jobs of a window: %w", err)
		}

		if len(rows) > limit {
			rows, partial = rows[:limit], true
		}

		out = make([]JobFact, 0, len(rows))
		for i := range rows {
			out = append(out, jobFactOf(&rows[i]))
		}

		return nil
	})

	return out, partial, err
}

func jobFactOf(r *ledgerdb.ListJobFactsRow) JobFact {
	fact := JobFact{
		LeaseID: r.LeaseID, Tier: r.Tier, Node: r.Node, Repo: r.Repo, WorkflowRef: r.WorkflowRef,
		JobName: r.JobName, RunID: r.RunID, RunAttempt: r.RunAttempt, Result: r.Result,
		Conclusion: r.Conclusion, Disruption: r.Disruption, StartedAt: parseStamp(r.StartedAt),
		ResultAt: parseStamp(r.ResultAt), GitHubQueuedAt: parseStamp(r.GithubQueuedAt),
		VCPU: r.Vcpu, Memory: r.Memory, PriceMicrosPerHour: r.PriceMicrosPerHour, InstanceType: r.InstanceType,
	}
	if r.HasUsage == 0 {
		return fact
	}

	var unmeasured []string
	if r.Unmeasured != "" {
		unmeasured = strings.Split(r.Unmeasured, ",")
	}
	fact.Usage = &JobUsage{
		Unmeasured: unmeasured, WindowMillis: r.WindowMs, CPUUserMicros: r.CpuUserUs,
		CPUSystemMicros: r.CpuSystemUs, GuestCPUMicros: r.GuestCpuUs, MemoryPeakBytes: r.MemoryPeakBytes,
		OOMKills: r.OomKills, CPUSomeMicros: r.CpuSomeUs, EnergyActiveMicrojoules: r.EnergyActiveUj,
		EnergyIdleMicrojoules: r.EnergyIdleUj, EnergySource: r.EnergySource,
	}

	return fact
}

// Exemplar is one job's value in a distribution, so a number leads to a job.
type Exemplar struct {
	Value time.Duration
	Lease string
}

// DurationSummary is one distribution's percentiles, each nearest rank and each
// the job that holds it. Count is zero for an empty distribution, which has no
// percentiles rather than percentiles of zero.
type DurationSummary struct {
	Count int
	P50   Exemplar
	P90   Exemplar
	P99   Exemplar
}

// SummarizeDurations is the distribution of samples, which it sorts. TIES BY
// LEASE, so the job named at a percentile is the same on every run over the same
// rows.
func SummarizeDurations(samples []Exemplar) DurationSummary {
	if len(samples) == 0 {
		return DurationSummary{}
	}

	slices.SortFunc(samples, func(x, y Exemplar) int {
		return cmp.Or(cmp.Compare(x.Value, y.Value), cmp.Compare(x.Lease, y.Lease))
	})

	n := len(samples)
	at := func(perTenThousand int) Exemplar { return samples[NearestRank(perTenThousand, n)-1] }

	return DurationSummary{Count: n, P50: at(5000), P90: at(9000), P99: at(9900)}
}

// Percentile is the nearest-rank value of sorted, which is not empty, at a
// percentile given in parts per ten thousand.
func Percentile[T any](sorted []T, perTenThousand int) T {
	return sorted[NearestRank(perTenThousand, len(sorted))-1]
}

// jobDetailPage is how many jobs' detail one read transaction carries. A job's
// series is at most MaxUsageSeriesBytes and its guest report MaxGuestReportBytes,
// a third more again as the base64 the ledger keeps them in, so a page holds at
// most about 64 MiB however large its jobs ran.
const jobDetailPage = 64

// JobDetail is one started job's per-sample detail as the ledger keeps it. Its
// series and its guest report are read back only when asked for, so a caller that
// needs neither, or one only after the other, reads no more than it uses.
type JobDetail struct {
	LeaseID string
	row     *ledgerdb.ListJobDetailPageRow
}

// Series is the job's series, nil where none is kept. A row the ledger cannot read
// back is an error naming the lease, never no series.
func (d *JobDetail) Series() (*UsageSeries, error) {
	r := d.row
	if r.HasSeries != 1 {
		return nil, nil //nolint:nilnil // no series kept is a state, not an error
	}

	series, err := usageSeriesOf(r.LeaseID, r.SeriesCodec, r.Series)
	if err != nil {
		return nil, err
	}

	return &series, nil
}

// Guest is the job's guest report, nil where none is kept. A row the ledger cannot
// read back is an error naming the lease, never no report.
func (d *JobDetail) Guest() (*RecordedGuestReport, error) {
	r := d.row
	if r.HasGuest != 1 {
		return nil, nil //nolint:nilnil // no report kept is a state, not an error
	}

	guest, err := guestReportOf(&ledgerdb.JobGuestReport{
		LeaseID: r.LeaseID, Node: r.GuestNode, RecordedAt: r.GuestRecordedAt,
		AgentVersion: r.GuestAgentVersion, AgentSchema: r.GuestAgentSchema, Codec: r.GuestCodec,
		Data: r.GuestData, Accepted: r.GuestAccepted, Refused: r.GuestRefused,
		DroppedBytes: r.GuestDroppedBytes, Hello: r.GuestHello, FinalSeen: r.GuestFinalSeen,
		NodeRestarted: r.GuestNodeRestarted, FirstReceivedAt: r.GuestFirstReceivedAt,
		LastReceivedAt: r.GuestLastReceivedAt,
	})
	if err != nil {
		return nil, err
	}

	return &guest, nil
}

// JobDetails visits the detail of every job that started in [from, until) and
// still has some kept, newest start first. A job whose detail was retired, or
// never sent, is not visited.
//
// A READ TRANSACTION A PAGE, NEVER ONE A JOB, AND NONE WHILE visit RUNS. Each
// page's rows are copied out and its transaction ended before they are visited,
// so no snapshot is held while a caller decodes a page: on SQLite a held snapshot
// is a WAL the control plane's checkpoints cannot reset.
//
// THE PAGES ARE NOT ONE SNAPSHOT: a job whose detail the control plane retires
// between two pages is not visited, which is what a reader that came a moment
// later would have seen, and no job is visited twice.
func (a *Allocator) JobDetails(ctx context.Context, from, until time.Time, visit func(*JobDetail) error) error {
	return a.jobDetails(ctx, from, until, jobDetailPage, visit)
}

func (a *Allocator) jobDetails(ctx context.Context, from, until time.Time, page int,
	visit func(*JobDetail) error,
) error {
	params := ledgerdb.ListJobDetailPageParams{Since: ts(from), BeforeAt: ts(until), MaxRows: int64(page)}

	for {
		var rows []ledgerdb.ListJobDetailPageRow

		if err := a.db.View(ctx, func(q querier) error {
			var err error

			rows, err = state.ReadQueries(q).ListJobDetailPage(ctx, params)
			if err != nil {
				return fmt.Errorf("alloc: read a page of the window's job detail: %w", err)
			}

			return nil
		}); err != nil {
			return err
		}

		for i := range rows {
			// A CALLER STOPPED MID-PAGE IS STOPPED, not handed the rest of a page it
			// would take for a whole window: the last page reads nothing more that
			// could notice.
			if err := ctx.Err(); err != nil {
				return err
			}

			if err := visit(&JobDetail{LeaseID: rows[i].LeaseID, row: &rows[i]}); err != nil {
				return err
			}
		}

		// The last page: a caller stopped during it is stopped, not done.
		if len(rows) < page {
			return ctx.Err()
		}

		last := &rows[len(rows)-1]
		params.BeforeAt, params.BeforeLease = last.StartedAt, last.LeaseID
	}
}

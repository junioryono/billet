// Package jobrecord is one job's record as the ledger holds it: what
// `billet jobs show --json` prints and what the control plane's API serves
// (ADR-034). It is the one read path for both, so a field added for one reaches
// the other, and the reports that word a job (the text report and its page)
// read the same readers.
//
// Nothing here asks GitHub. Everything a job's guest reported is decoded and
// shown labelled as the guest's, and nothing billet decides reads it.
package jobrecord

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/usage"
)

// Record is one job's record, for a program. An empty string is a field the
// ledger has no value for.
type Record struct {
	Lease       string `json:"lease"`
	Tier        string `json:"tier"`
	Node        string `json:"node"`
	Provider    string `json:"provider"`
	VCPU        int64  `json:"vcpu"`
	MemoryBytes int64  `json:"memory_bytes"`
	GitHubJobID string `json:"github_job_id"`
	RunID       int64  `json:"run_id"`
	// GitHubRunID is the run of the job that started, which for a pooled runner
	// may differ from RunID, the run the lease was assigned; zero is not
	// recorded.
	GitHubRunID int64 `json:"github_run_id"`
	// RunAttempt is which attempt of that run the job was, from GitHub's REST
	// record; zero is not recorded, never a first attempt.
	RunAttempt int64 `json:"run_attempt"`
	// RequestID is GitHub's runner request id, zero for a pooled lease, whose
	// negative id is billet's own scheduler identity and nothing GitHub shows.
	RequestID   int64  `json:"request_id"`
	JobName     string `json:"job_name"`
	Repository  string `json:"repository"`
	WorkflowRef string `json:"workflow_ref"`
	Event       string `json:"event"`
	Result      string `json:"result"`
	Conclusion  string `json:"conclusion"`
	QueuedAt    string `json:"queued_at"`
	AssignedAt  string `json:"assigned_at"`
	StartedAt   string `json:"started_at"`
	FinishedAt  string `json:"finished_at"`
	// GitHubQueuedAt, GitHubScaleSetAssignedAt and GitHubRunnerAssignedAt are
	// GitHub's clock; BoughtAt is when billet bought the lease, on billet's.
	GitHubQueuedAt           string `json:"github_queued_at"`
	GitHubScaleSetAssignedAt string `json:"github_scale_set_assigned_at"`
	GitHubRunnerAssignedAt   string `json:"github_runner_assigned_at"`
	BoughtAt                 string `json:"bought_at"`
	// LaunchedAt, RegisteredAt, CustodyAt, TeardownAt and QuarantinedAt are
	// when the lease first entered each part of its life, on billet's clock; an
	// empty one was never entered or not recorded.
	LaunchedAt    string `json:"launched_at"`
	RegisteredAt  string `json:"registered_at"`
	CustodyAt     string `json:"custody_at"`
	TeardownAt    string `json:"teardown_at"`
	QuarantinedAt string `json:"quarantined_at"`
	// RunnerID is GitHub's id for the runner registered, zero when none was
	// recorded; LaunchIncarnation is the node process that launched the job and
	// HolderIncarnation the one the ledger last recorded holding its compute,
	// which for a quarantined lease is the holder before the quarantine.
	RunnerID          int64  `json:"runner_id"`
	LaunchIncarnation string `json:"launch_incarnation"`
	HolderIncarnation string `json:"holder_incarnation"`
	// FailureReason is why billet failed the lease, and Disruption what its own
	// infrastructure did to the job, with when; empty when none was recorded.
	FailureReason string `json:"failure_reason"`
	Disruption    string `json:"disruption"`
	DisruptedAt   string `json:"disrupted_at"`
	// RerunDecision is what became of the job's chance of a re-run, with when and
	// against which attempt; empty and zero until one is decided.
	RerunDecision  string `json:"rerun_decision"`
	RerunDecidedAt string `json:"rerun_decided_at"`
	RerunAttempt   int64  `json:"rerun_attempt"`
	// Cache is what each cache did for the job, as the node observed it; an
	// empty token was not observed.
	Cache Cache `json:"cache"`
	// DetailRetiredAt is when the job's series, destinations and guest report
	// were deleted past the deployment's retention, empty while they are kept.
	DetailRetiredAt string     `json:"detail_retired_at"`
	Usage           *UsageJSON `json:"usage"`
	// EnergyEstimate is the energy cloudenergy's model gives a job on a bought
	// shape that no host measured, null for every other job. It is never a
	// measurement and never part of Usage.
	EnergyEstimate *EnergyEstimateJSON `json:"energy_estimate"`
	// Prediction is what a controller refreshing hourly would have predicted
	// the job's runtime to be when it started, beside the runtime and the
	// error once it finished; null for a job that never started.
	Prediction *PredictionJSON `json:"prediction"`
	// PredictionUnavailable is why there is no prediction when the history
	// could not be read, and absent otherwise.
	PredictionUnavailable string `json:"prediction_unavailable,omitempty"`
	// Guest is what the job's own VM reported, null when no row was recorded.
	Guest *GuestJSON `json:"guest"`
	// Egress is what the host saw of the job's network, null when no row was
	// recorded, and EgressUnreadable why a row that was could not be read.
	Egress           *EgressJSON `json:"egress"`
	EgressUnreadable string      `json:"egress_unreadable,omitempty"`
	// Tests is the test suites and cases the job's own VM reported.
	Tests TestsJSON `json:"tests"`
	// HeadSHA and HeadBranch are the commit and branch from GitHub's record of the job.
	HeadSHA    string `json:"head_sha"`
	HeadBranch string `json:"head_branch"`
	// Window is present only when a window was asked for.
	Window *WindowJSON `json:"window,omitempty"`
}

// Cache is each cache's token for one job, verbatim.
type Cache struct {
	Image           string `json:"image"`
	ImageGeneration string `json:"image_generation"`
	Actions         string `json:"actions"`
	Sticky          string `json:"sticky"`
	Git             string `json:"git"`
	Bazel           string `json:"bazel"`
	Go              string `json:"go"`
	Npm             string `json:"npm"`
}

// UsageJSON is what the host measured. Groups answers for every group, with
// the OOM count unmeasured whenever memory is, so a reader never re-derives
// which zeros were read. Series is the per-sample series' account of its own
// sampling, null when none is on the host's clock, and SeriesUnavailable then
// says why: none was recorded, it has no clock, or it could not be read.
type UsageJSON struct {
	Node              string          `json:"node"`
	RecordedAt        string          `json:"recorded_at"`
	Groups            map[string]bool `json:"measured"`
	Series            *SeriesJSON     `json:"series"`
	SeriesUnavailable string          `json:"series_unavailable,omitempty"`
	alloc.JobUsage
}

// UsageGroups is every group a usage report answers for.
var UsageGroups = []string{alloc.UsageCPU, alloc.UsageThreads, alloc.UsageMemory, alloc.UsageOOM,
	alloc.UsageIO, alloc.UsageNet, alloc.UsagePressure, alloc.UsageEnergy}

// Parts is what one job's record is built from, each read by this package's
// readers. Usage is nil with no report, Guest nil with no row, and Window nil
// unless one was asked for.
type Parts struct {
	Job       alloc.JobRecord
	Usage     *alloc.RecordedUsage
	Timeline  *usage.Timeline
	Unaligned string
	Guest     *Guest
	Egress    Egress
	Tests     Tests
	Window    *WindowJSON
}

// Build is one job's record from its parts. A job with no usage report has a
// null usage, and one with no guest report a null guest, never a report of
// zeros.
func Build(p Parts) Record {
	rec, u := p.Job, p.Usage
	out := Record{
		Lease: rec.LeaseID, Tier: rec.Tier, Node: rec.Node, Provider: rec.ChosenProvider,
		VCPU: rec.VCPU, MemoryBytes: rec.Memory, GitHubJobID: rec.Job.JobID, RunID: rec.RunID,
		RequestID: max(rec.RequestID, 0), JobName: rec.Job.Name, Repository: rec.Repo,
		WorkflowRef: rec.Job.WorkflowRef, Event: rec.Job.Event, Result: rec.Result,
		Conclusion: rec.Conclusion, QueuedAt: rec.QueuedAt, AssignedAt: rec.AssignedAt,
		StartedAt: rec.StartedAt, FinishedAt: rec.FinishedAt, Guest: GuestJSONOf(p.Guest),
		Tests: TestsJSONOf(p.Tests), Window: p.Window, HeadSHA: rec.Job.HeadSHA, HeadBranch: rec.Job.HeadBranch,
		Prediction: PredictionJSONOf(rec), PredictionUnavailable: rec.NotPredicted,
		GitHubQueuedAt: rec.GitHubQueuedAt, GitHubScaleSetAssignedAt: rec.GitHubScaleSetAssignedAt,
		GitHubRunnerAssignedAt: rec.GitHubRunnerAssignedAt, BoughtAt: rec.BoughtAt,
		DetailRetiredAt: rec.DetailRetiredAt,
		GitHubRunID:     rec.GitHubRunID, RunAttempt: rec.Job.RunAttempt,
		LaunchedAt: rec.LaunchedAt, RegisteredAt: rec.RegisteredAt,
		CustodyAt: rec.CustodyAt, TeardownAt: rec.TeardownAt, QuarantinedAt: rec.QuarantinedAt,
		RunnerID: rec.RunnerID, LaunchIncarnation: rec.LaunchIncarnation,
		HolderIncarnation: rec.HolderIncarnation, FailureReason: rec.FailureReason,
		Disruption: rec.Disruption, DisruptedAt: rec.DisruptedAt,
		RerunDecision: string(rec.RerunDecision), RerunDecidedAt: rec.RerunDecidedAt, RerunAttempt: rec.RerunAttempt,
		Cache: Cache{
			Image: string(rec.Caches.ImageCache), ImageGeneration: rec.Caches.CacheGeneration,
			Actions: string(rec.Caches.ActionsCache), Sticky: string(rec.Caches.Sticky),
			Git: string(rec.Caches.Git), Bazel: string(rec.Caches.Bazel), Go: string(rec.Caches.Go),
			Npm: string(rec.Caches.Npm),
		},
	}
	out.EnergyEstimate = EnergyEstimateJSONOf(RecordEnergyEstimate(rec, u))
	out.EgressUnreadable = p.Egress.Unreadable
	if r := p.Egress.Row; r != nil {
		out.Egress = &EgressJSON{Node: r.Node, RecordedAt: r.RecordedAt, JobEgress: r.JobEgress}
	}
	if u != nil {
		groups := make(map[string]bool, len(UsageGroups))
		for _, g := range UsageGroups {
			groups[g] = u.Measured(g)
		}
		out.Usage = &UsageJSON{Node: u.Node, RecordedAt: u.RecordedAt, Groups: groups, Series: SeriesJSONOf(p.Timeline),
			SeriesUnavailable: SeriesUnavailable(p.Timeline, p.Unaligned),
			JobUsage:          u.JobUsage}
	}

	return out
}

// Encode writes the record as an indented JSON object and a newline, which is
// what `billet jobs show --json` prints.
func (r Record) Encode(w io.Writer) error {
	body, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the job record: %w", err)
	}
	if _, err := fmt.Fprintf(w, "%s\n", body); err != nil {
		return fmt.Errorf("write the job record: %w", err)
	}

	return nil
}

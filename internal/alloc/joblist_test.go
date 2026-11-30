package alloc

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
)

// listedJob is one job a list test assigns: when, on which tier, and which
// repository and workflow it ran.
type listedJob struct {
	at       time.Duration
	tier     string
	repo     string
	workflow string
}

// listFleet is an allocator with room for every job a list test assigns at once,
// on two tiers, and the moment its clock starts at.
func listFleet(t *testing.T) (*Allocator, *time.Time, time.Time) {
	t.Helper()

	start := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	now := start

	small, large := tier("small", 1, config.GiB), tier("large", 2, 2*config.GiB)
	small.Provider, large.Provider = config.ProviderDocker, config.ProviderDocker

	a := newBareAllocator(t, Limits{MaxVCPU: 1000, MaxMemory: 4000 * config.GiB},
		[]config.Tier{small, large}, WithClock(func() time.Time { return now }), WithLeaseTTL(time.Hour))
	mustRegister(t, a, NodeRegistration{Name: "epyc-1", Provider: config.ProviderDocker, VCPU: 64,
		Memory: 256 * config.GiB})

	return a, &now, start
}

// assignListed assigns each job at its offset from start, on the run 9000+i,
// records which job it ran, and answers the leases as they stand afterwards, in
// the order given.
func assignListed(t *testing.T, a *Allocator, now *time.Time, start time.Time, jobs []listedJob) []*Lease {
	t.Helper()

	leases := make([]*Lease, 0, len(jobs))
	for i, j := range jobs {
		*now = start.Add(j.at)

		lease, err := a.Reserve(t.Context(), j.tier)
		if err != nil {
			t.Fatalf("Reserve %d: %v", i, err)
		}
		if err := a.Bind(t.Context(), lease.ID, lease.Epoch, "epyc-1"); err != nil {
			t.Fatalf("Bind %d: %v", i, err)
		}
		fresh, err := a.Lease(t.Context(), lease.ID)
		if err != nil {
			t.Fatalf("Lease %d: %v", i, err)
		}
		if err := a.Assign(t.Context(), fresh.ID, fresh.Epoch, int64(9000+i), int64(100+i)); err != nil {
			t.Fatalf("Assign %d: %v", i, err)
		}

		owner, name, _ := strings.Cut(j.repo, "/")
		if err := a.RecordJobIdentity(t.Context(), fresh.ID, HistoryJob{JobID: "job-" + fresh.ID, Owner: owner,
			Repository: name, WorkflowRef: j.workflow, Name: "build"}); err != nil {
			t.Fatalf("RecordJobIdentity %d: %v", i, err)
		}

		assigned, err := a.Lease(t.Context(), fresh.ID)
		if err != nil {
			t.Fatalf("Lease %d after Assign: %v", i, err)
		}
		leases = append(leases, assigned)
	}

	return leases
}

// listAll pages through ListJobs limit at a time and answers the leases in the
// order the pages gave them.
func listAll(t *testing.T, a *Allocator, f JobFilter, limit int) []string {
	t.Helper()

	var (
		out   []string
		after JobCursor
	)

	for range 100 {
		page, err := a.ListJobs(t.Context(), f, after, limit)
		if err != nil {
			t.Fatalf("ListJobs after %+v: %v", after, err)
		}
		for i := range page {
			out = append(out, page[i].LeaseID)
		}
		if len(page) < limit {
			return out
		}
		after = page[len(page)-1].Cursor()
	}

	t.Fatal("ListJobs never ran out of pages")

	return nil
}

func idsOf(leases []*Lease, at ...int) []string {
	out := make([]string, 0, len(at))
	for _, i := range at {
		out = append(out, leases[i].ID)
	}

	return out
}

const ciMain = "acme/api/.github/workflows/ci.yml@refs/heads/main"

// THE LIST IS NEWEST FIRST, AND A PAGE BOUNDARY NEVER REPEATS OR SKIPS A JOB,
// three of them assigned in the same instant included: the tie is broken by
// lease, in the order and in the cursor alike.
func TestJobsArePagedNewestFirstWithoutRepeatsOrGaps(t *testing.T) {
	a, now, start := listFleet(t)
	leases := assignListed(t, a, now, start, []listedJob{
		{0, "small", "acme/api", ciMain},
		{time.Minute, "small", "acme/api", ciMain},
		{2 * time.Minute, "large", "acme/web", ciMain},
		{2 * time.Minute, "small", "acme/api", ciMain},
		{2 * time.Minute, "small", "acme/api", ciMain},
		{3 * time.Minute, "large", "acme/api", ciMain},
		{4 * time.Minute, "small", "acme/web", ciMain},
	})

	// Newest first: the last job, the one before it, then the three assigned at
	// two minutes in descending lease order, then the first two.
	tied := idsOf(leases, 2, 3, 4)
	slices.SortFunc(tied, func(x, y string) int { return strings.Compare(y, x) })
	want := slices.Concat(idsOf(leases, 6, 5), tied, idsOf(leases, 1, 0))

	whole := JobFilter{Since: start, Until: start.Add(time.Hour)}
	for _, limit := range []int{1, 2, 3, 7, 50} {
		if got := listAll(t, a, whole, limit); !slices.Equal(got, want) {
			t.Errorf("pages of %d gave %v; want %v", limit, got, want)
		}
	}
}

// THE TIER AND THE WINDOW NARROW ON THEIR OWN AND TOGETHER: the window's start
// is inclusive and its end exclusive, on billet's clock at assignment.
func TestTheTierAndTheWindowNarrowTheList(t *testing.T) {
	a, now, start := listFleet(t)
	leases := assignListed(t, a, now, start, []listedJob{
		{0, "small", "acme/api", ciMain},
		{time.Minute, "small", "acme/api", ciMain},
		{2 * time.Minute, "large", "acme/web", ciMain},
		{3 * time.Minute, "large", "acme/api", ciMain},
	})
	window := JobFilter{Since: start, Until: start.Add(time.Hour)}

	for _, tc := range []struct {
		name   string
		filter func(JobFilter) JobFilter
		want   []int
	}{
		{"no filter", func(f JobFilter) JobFilter { return f }, []int{3, 2, 1, 0}},
		{"a tier", func(f JobFilter) JobFilter { f.Tier = "large"; return f }, []int{3, 2}},
		{"a tier nothing ran on", func(f JobFilter) JobFilter { f.Tier = "huge"; return f }, nil},
		{"the window's start is inclusive", func(f JobFilter) JobFilter {
			f.Since = start.Add(2 * time.Minute)
			return f
		}, []int{3, 2}},
		{"the window's end is exclusive", func(f JobFilter) JobFilter {
			f.Until = start.Add(2 * time.Minute)
			return f
		}, []int{1, 0}},
		{"a tier in a window", func(f JobFilter) JobFilter {
			f.Tier, f.Until = "large", start.Add(3*time.Minute)
			return f
		}, []int{2}},
	} {
		want := idsOf(leases, tc.want...)
		if got := listAll(t, a, tc.filter(window), 2); !slices.Equal(got, want) {
			t.Errorf("%s: got %v; want %v", tc.name, got, want)
		}
	}
}

// A SUMMARY CARRIES THE RUN THAT STARTED, NEVER THE ONE THE LEASE WAS ASSIGNED,
// and the usage it has: a job with no report has none, never one of zeros.
func TestAJobSummaryCarriesWhatTheListShows(t *testing.T) {
	a, now, start := listFleet(t)
	leases := assignListed(t, a, now, start, []listedJob{
		{0, "small", "acme/api", ciMain},
		{time.Minute, "small", "acme/web", ciMain},
	})

	// The first job's runner started a job of run 4242, not the 9000 it was
	// assigned; the second has no start recorded, so no run is known.
	if err := a.RecordJobIdentity(t.Context(), leases[0].ID, HistoryJob{JobID: "job-" + leases[0].ID,
		RunID: 4242}); err != nil {
		t.Fatalf("RecordJobIdentity: %v", err)
	}
	if err := a.RecordLeaseUsage(t.Context(), leases[0].ID, leases[0].Epoch, measuredUsage(), nil); err != nil {
		t.Fatalf("RecordLeaseUsage: %v", err)
	}

	page, err := a.ListJobs(t.Context(), JobFilter{Since: start, Until: start.Add(time.Hour)}, JobCursor{}, 10)
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(page) != 2 || page[1].LeaseID != leases[0].ID || page[0].LeaseID != leases[1].ID {
		t.Fatalf("page = %+v", page)
	}

	started, unstarted := page[1], page[0]
	if started.GitHubRunID != 4242 || unstarted.GitHubRunID != 0 {
		t.Errorf("runs %d and %d; want the started 4242 and none, never the assigned 9000 and 9001",
			started.GitHubRunID, unstarted.GitHubRunID)
	}
	if started.Tier != "small" || started.Node != "epyc-1" || started.Repo != "acme/api" ||
		started.WorkflowRef != ciMain || started.JobName != "build" || started.VCPU != 1 ||
		started.QueuedAt != ts(start) {
		t.Errorf("summary = %+v", started)
	}

	u := started.Usage
	if u == nil || u.CPUUserMicros != 45_000_000 || u.CPUSystemMicros != 5_000_000 ||
		u.MemoryPeakBytes != 8<<30 || u.WindowMillis != 60_000 || !slices.Equal(u.Unmeasured, []string{UsageIO, UsageEnergy}) {
		t.Errorf("usage = %+v; want the report recorded", u)
	}
	if unstarted.Usage != nil {
		t.Errorf("a job with no report has usage %+v", unstarted.Usage)
	}
	if c := started.Cursor(); c.QueuedAt != ts(start) || c.LeaseID != leases[0].ID || c.Zero() {
		t.Errorf("cursor = %+v", c)
	}
}

// A REQUEST THE LIST CANNOT ANSWER IS REFUSED, never read as an empty list or as
// the first page.
func TestAJobListItCannotAnswerIsRefused(t *testing.T) {
	a, _, start := listFleet(t)
	window := JobFilter{Since: start, Until: start.Add(time.Hour)}

	for _, tc := range []struct {
		name   string
		filter JobFilter
		after  JobCursor
		limit  int
		want   string
	}{
		{"no rows", window, JobCursor{}, 0, "holds 1 to"},
		{"too many rows", window, JobCursor{}, MaxJobListPage + 1, "holds 1 to"},
		{"no start", JobFilter{Until: start}, JobCursor{}, 10, "both ends"},
		{"no end", JobFilter{Since: start}, JobCursor{}, 10, "both ends"},
		{"an end before the start", JobFilter{Since: start, Until: start}, JobCursor{}, 10, "ends after"},
		{"a cursor with no lease", window, JobCursor{QueuedAt: ts(start)}, 10, "or neither"},
		{"a cursor with no time", window, JobCursor{LeaseID: "abc"}, 10, "or neither"},
		{"a cursor in another format", window, JobCursor{QueuedAt: start.Format(time.RFC3339), LeaseID: "abc"},
			10, "not one the ledger wrote"},
		{"a cursor that is not a time", window, JobCursor{QueuedAt: "~", LeaseID: "abc"}, 10,
			"not one the ledger wrote"},
	} {
		if _, err := a.ListJobs(t.Context(), tc.filter, tc.after, tc.limit); err == nil ||
			!strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want one saying %q", tc.name, err, tc.want)
		}
	}
}

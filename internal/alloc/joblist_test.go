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

// assignListed assigns each job at its offset from start, records which job it
// ran, and answers the leases in the order given.
func assignListed(t *testing.T, a *Allocator, now *time.Time, start time.Time, jobs []listedJob) []string {
	t.Helper()

	leases := make([]string, 0, len(jobs))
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
		if err := a.Assign(t.Context(), fresh.ID, fresh.Epoch, 0, int64(100+i)); err != nil {
			t.Fatalf("Assign %d: %v", i, err)
		}

		owner, name, _ := strings.Cut(j.repo, "/")
		if err := a.RecordJobIdentity(t.Context(), fresh.ID, HistoryJob{JobID: "job-" + fresh.ID, Owner: owner,
			Repository: name, WorkflowRef: j.workflow, Name: "build"}); err != nil {
			t.Fatalf("RecordJobIdentity %d: %v", i, err)
		}

		leases = append(leases, fresh.ID)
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

const (
	ciMain   = "acme/api/.github/workflows/ci.yml@refs/heads/main"
	ciBranch = "acme/api/.github/workflows/ci.yml@refs/heads/feature"
	ciLong   = "acme/api/.github/workflows/ci.yml.bak@refs/heads/main"
	webCI    = "acme/web/.github/workflows/ci.yml@refs/heads/main"
)

// THE LIST IS NEWEST FIRST, AND A PAGE BOUNDARY NEVER REPEATS OR SKIPS A JOB,
// three of them assigned in the same instant included: the tie is broken by
// lease, in the order and in the cursor alike.
func TestJobsArePagedNewestFirstWithoutRepeatsOrGaps(t *testing.T) {
	a, now, start := listFleet(t)
	leases := assignListed(t, a, now, start, []listedJob{
		{0, "small", "acme/api", ciMain},
		{time.Minute, "small", "acme/api", ciMain},
		{2 * time.Minute, "large", "acme/web", webCI},
		{2 * time.Minute, "small", "acme/api", ciBranch},
		{2 * time.Minute, "small", "acme/api", ciMain},
		{3 * time.Minute, "large", "acme/api", ciLong},
		{4 * time.Minute, "small", "acme/web", webCI},
	})

	whole := JobFilter{Since: start, Until: start.Add(time.Hour)}

	// Newest first: the last job, the one before it, then the three assigned at
	// two minutes in descending lease order, then the first two.
	tied := []string{leases[2], leases[3], leases[4]}
	slices.SortFunc(tied, func(x, y string) int { return strings.Compare(y, x) })
	want := append(append([]string{leases[6], leases[5]}, tied...), leases[1], leases[0])

	for _, limit := range []int{1, 2, 3, 7, 50} {
		if got := listAll(t, a, whole, limit); !slices.Equal(got, want) {
			t.Errorf("pages of %d gave %v; want %v", limit, got, want)
		}
	}
}

// EACH FILTER NARROWS ON ITS OWN AND TOGETHER: the repository without case, the
// workflow on every ref or exactly one, never a longer file name that shares its
// prefix, the tier, and the window on billet's clock at assignment.
func TestEachJobFilterNarrowsTheList(t *testing.T) {
	a, now, start := listFleet(t)
	leases := assignListed(t, a, now, start, []listedJob{
		{0, "small", "acme/api", ciMain},               // 0
		{time.Minute, "small", "Acme/API", ciBranch},   // 1
		{2 * time.Minute, "large", "acme/web", webCI},  // 2
		{3 * time.Minute, "large", "acme/api", ciLong}, // 3
	})
	window := JobFilter{Since: start, Until: start.Add(time.Hour)}

	for _, tc := range []struct {
		name   string
		filter func(JobFilter) JobFilter
		want   []int
	}{
		{"no filter", func(f JobFilter) JobFilter { return f }, []int{3, 2, 1, 0}},
		{"repository, any case", func(f JobFilter) JobFilter { f.Repository = "ACME/api"; return f }, []int{3, 1, 0}},
		{"another repository", func(f JobFilter) JobFilter { f.Repository = "acme/web"; return f }, []int{2}},
		{"a repository nothing ran", func(f JobFilter) JobFilter { f.Repository = "acme/none"; return f }, nil},
		{"every ref of a workflow", func(f JobFilter) JobFilter {
			f.Workflow = "acme/api/.github/workflows/ci.yml"
			return f
		}, []int{1, 0}},
		{"one ref of a workflow", func(f JobFilter) JobFilter { f.Workflow = ciBranch; return f }, []int{1}},
		{"a prefix of a file name", func(f JobFilter) JobFilter {
			f.Workflow = "acme/api/.github/workflows/ci"
			return f
		}, nil},
		{"a tier", func(f JobFilter) JobFilter { f.Tier = "large"; return f }, []int{3, 2}},
		{"tier and repository", func(f JobFilter) JobFilter {
			f.Tier, f.Repository = "large", "acme/api"
			return f
		}, []int{3}},
		{"the window's start is inclusive", func(f JobFilter) JobFilter {
			f.Since = start.Add(2 * time.Minute)
			return f
		}, []int{3, 2}},
		{"the window's end is exclusive", func(f JobFilter) JobFilter {
			f.Until = start.Add(2 * time.Minute)
			return f
		}, []int{1, 0}},
	} {
		var want []string
		for _, i := range tc.want {
			want = append(want, leases[i])
		}
		if got := listAll(t, a, tc.filter(window), 2); !slices.Equal(got, want) {
			t.Errorf("%s: got %v; want %v", tc.name, got, want)
		}
	}
}

// A SUMMARY CARRIES THE RUN THAT STARTED AND THE USAGE IT HAS, and says when it
// has none: a job with no report has a nil usage, never one of zeros.
func TestAJobSummaryCarriesWhatTheListShows(t *testing.T) {
	a, now, start := listFleet(t)
	leases := assignListed(t, a, now, start, []listedJob{{0, "small", "acme/api", ciMain}})

	page, err := a.ListJobs(t.Context(), JobFilter{Since: start, Until: start.Add(time.Hour)}, JobCursor{}, 10)
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(page) != 1 {
		t.Fatalf("got %d jobs; want 1", len(page))
	}

	s := page[0]
	if s.LeaseID != leases[0] || s.Tier != "small" || s.Node != "epyc-1" || s.Repo != "acme/api" ||
		s.WorkflowRef != ciMain || s.JobName != "build" || s.VCPU != 1 || s.Usage != nil ||
		s.QueuedAt != ts(start) || s.GitHubRunID != 0 {
		t.Errorf("summary = %+v", s)
	}
	if c := s.Cursor(); c.QueuedAt != ts(start) || c.LeaseID != leases[0] || c.Zero() {
		t.Errorf("cursor = %+v", c)
	}
}

// A REQUEST THE LIST CANNOT ANSWER IS REFUSED, never read as an empty list.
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
		{"a cursor with no lease", window, JobCursor{QueuedAt: ts(start)}, 10, "names the lease"},
	} {
		if _, err := a.ListJobs(t.Context(), tc.filter, tc.after, tc.limit); err == nil ||
			!strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want one saying %q", tc.name, err, tc.want)
		}
	}
}

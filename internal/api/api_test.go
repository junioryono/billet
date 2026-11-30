package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apischema"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/openapi"
	"github.com/junioryono/billet/internal/webauth"
)

var now = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// stamp is a time as the ledger writes it.
func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z07:00") }

// fakeJobs is the ledger as the API reads it: rows in memory, listed as
// ListJobs lists them, and records by lease.
type fakeJobs struct {
	rows    []alloc.JobSummary
	records map[string]jobrecord.Record
	err     error
	reads   int
	listed  int
}

func (f *fakeJobs) List(_ context.Context, flt alloc.JobFilter, after alloc.JobCursor, limit int,
) ([]alloc.JobSummary, error) {
	f.listed++
	if f.err != nil {
		return nil, f.err
	}

	rows := slices.Clone(f.rows)
	slices.SortFunc(rows, func(a, b alloc.JobSummary) int {
		if c := strings.Compare(b.QueuedAt, a.QueuedAt); c != 0 {
			return c
		}

		return strings.Compare(b.LeaseID, a.LeaseID)
	})

	var out []alloc.JobSummary
	for _, r := range rows {
		switch {
		case r.QueuedAt < stamp(flt.Since) || r.QueuedAt >= stamp(flt.Until):
		case flt.Tier != "" && r.Tier != flt.Tier:
		case !after.Zero() && (r.QueuedAt > after.QueuedAt || (r.QueuedAt == after.QueuedAt && r.LeaseID >= after.LeaseID)):
		default:
			out = append(out, r)
		}
		if len(out) == limit {
			break
		}
	}

	return out, nil
}

func (f *fakeJobs) Record(_ context.Context, lease string) (jobrecord.Record, error) {
	f.reads++
	if f.err != nil {
		return jobrecord.Record{}, f.err
	}
	r, ok := f.records[lease]
	if !ok {
		return jobrecord.Record{}, alloc.ErrLeaseNotFound
	}

	return r, nil
}

// lease is the nth lease id.
func lease(n int) string { return fmt.Sprintf("%032x", n) }

// row is a job of repo, assigned minutes before now.
func row(n int, repo string, minutes int) alloc.JobSummary {
	return alloc.JobSummary{LeaseID: lease(n), Tier: "small", Node: "epyc-1", Repo: repo,
		WorkflowRef: repo + "/.github/workflows/ci.yml@refs/heads/main", JobName: "build",
		QueuedAt: stamp(now.Add(-time.Duration(minutes) * time.Minute)), VCPU: 2, Memory: 4 << 30}
}

// grantFor is a GitHub person who sees repos.
func grantFor(t *testing.T, repos ...string) *webauth.Grant {
	t.Helper()

	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "octocat", SessionID: lease(999)}, webauth.NewScope(nil, repos), now.Add(time.Hour))
	t.Cleanup(g.End)

	return g
}

// schema is the document the API's answers are checked against.
var generated = sync.OnceValues(func() ([]byte, error) { return apischema.Generate("../..") })

func schema(t *testing.T) []byte {
	t.Helper()

	doc, err := generated()
	if err != nil {
		t.Fatalf("generate the document: %v", err)
	}

	return doc
}

// get serves one request as the grant, checks the answer against the document,
// and answers it.
func get(t *testing.T, jobs api.Jobs, g *webauth.Grant, pattern, target string) (int, []byte) {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, target, nil)
	if g != nil {
		req = req.WithContext(webauth.WithGrant(req.Context(), g))
	}
	rec := httptest.NewRecorder()
	api.New(jobs, func() time.Time { return now }).ServeHTTP(rec, req)

	body := rec.Body.Bytes()
	if err := openapi.Validate(schema(t), http.MethodGet, pattern, rec.Code, body); err != nil {
		t.Errorf("GET %s answered %d with what the document does not describe: %v\n%s", target, rec.Code, err, body)
	}

	return rec.Code, body
}

func codeOf(t *testing.T, body []byte) string {
	t.Helper()

	var e api.ErrorResponse
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("not an error body: %s", body)
	}

	return e.Error.Code
}

func leasesOf(t *testing.T, body []byte) ([]string, string) {
	t.Helper()

	var l api.JobList
	if err := json.Unmarshal(body, &l); err != nil {
		t.Fatalf("not a job list: %v\n%s", err, body)
	}
	out := make([]string, 0, len(l.Jobs))
	for _, j := range l.Jobs {
		out = append(out, j.Lease)
	}

	return out, l.NextCursor
}

// A REQUEST THE EDGE DID NOT AUTHENTICATE IS REFUSED, every route alike, and
// nothing is read for it.
func TestARequestWithNoGrantIsRefused(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{rows: []alloc.JobSummary{row(1, "acme/api", 1)}}
	for _, target := range []string{"/api/v1/session", "/api/v1/jobs", "/api/v1/jobs/" + lease(1)} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		api.New(jobs, func() time.Time { return now }).ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with no grant: %d", target, rec.Code)
		}
	}
	if jobs.listed+jobs.reads != 0 {
		t.Errorf("an unauthenticated request read the ledger %d times", jobs.listed+jobs.reads)
	}
}

// THE SESSION ROUTE SAYS WHO AND WHAT THEY SEE.
func TestTheSessionRouteSaysWhoAndWhat(t *testing.T) {
	t.Parallel()

	code, body := get(t, &fakeJobs{}, grantFor(t, "Acme/API", "acme/web"), "/api/v1/session", "/api/v1/session")
	var s api.SessionResponse
	if err := json.Unmarshal(body, &s); err != nil || code != http.StatusOK {
		t.Fatalf("%d %v %s", code, err, body)
	}
	if s.Subject != "octocat" || s.Kind != "github" || s.SessionID != lease(999) ||
		strings.Join(s.Scope.Repositories, ",") != "acme/api,acme/web" || len(s.Scope.Owners) != 0 ||
		s.ExpiresAt != now.Add(time.Hour).Format(time.RFC3339) {
		t.Errorf("session = %+v", s)
	}
}

// A LIST SHOWS ONLY THE REPOSITORIES THE CALLER MAY SEE, never a job whose
// repository was not recorded, newest first.
func TestAListShowsOnlyWhatTheCallerMaySee(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{rows: []alloc.JobSummary{row(1, "acme/api", 3), row(2, "acme/secret", 2), row(3, "", 1),
		row(4, "ACME/Api", 4)}}
	code, body := get(t, jobs, grantFor(t, "acme/api"), "/api/v1/jobs", "/api/v1/jobs")
	got, next := leasesOf(t, body)
	if code != http.StatusOK || strings.Join(got, ",") != lease(1)+","+lease(4) || next != "" {
		t.Errorf("%d: %v, next %q; want acme/api's two, newest first, and no more", code, got, next)
	}
}

// THE CALLER'S NARROWING: the repository and the workflow's owner and name
// without case, a workflow on every ref or exactly one, never a longer ref.
func TestAListNarrowsToWhatWasAskedFor(t *testing.T) {
	t.Parallel()

	r1, r2, r3, r4 := row(1, "acme/api", 1), row(2, "acme/api", 2), row(3, "acme/web", 3), row(4, "acme/api", 4)
	r2.WorkflowRef = "acme/api/.github/workflows/ci.yml@refs/heads/feature"
	r4.WorkflowRef = "acme/api/.github/workflows/ci.yml@refs/heads/main@extra"
	r3.Tier = "large"
	jobs := &fakeJobs{rows: []alloc.JobSummary{r1, r2, r3, r4}}
	g := grantFor(t, "acme/api", "acme/web")

	for query, want := range map[string][]int{
		"repository=ACME/Web":                                                    {3},
		"workflow=Acme/API/.github/workflows/ci.yml":                             {1, 2, 4},
		"workflow=acme/api/.github/workflows/ci.yml@refs/heads/main":             {1},
		"workflow=acme/api/.github/workflows/CI.yml":                             nil,
		"workflow=acme/api/.github/workflows/ci":                                 nil,
		"tier=large":                                                             {3},
		"since=" + now.Add(-150*time.Second).Format(time.RFC3339):                {1, 2},
		"until=" + now.Add(-150*time.Second).Format(time.RFC3339):                {3, 4},
		"repository=acme/api&workflow=acme/api/.github/workflows/ci.yml&limit=1": {1},
	} {
		code, body := get(t, jobs, g, "/api/v1/jobs", "/api/v1/jobs?"+query)
		got, _ := leasesOf(t, body)
		var wantLeases []string
		for _, n := range want {
			wantLeases = append(wantLeases, lease(n))
		}
		if code != http.StatusOK || !slices.Equal(got, wantLeases) {
			t.Errorf("%s: %d %v; want %v", query, code, got, wantLeases)
		}
	}
}

// A PAGE'S CURSOR CONTINUES THE LIST WITHOUT REPEATS OR GAPS, and a scan that
// reaches its budget answers short, with a cursor, rather than reading on.
func TestAListPagesAndBoundsItsScan(t *testing.T) {
	t.Parallel()

	var rows []alloc.JobSummary
	for i := range 7000 {
		repo := "acme/secret"
		if i == 0 || i == 1 || i == 6999 {
			repo = "acme/api"
		}
		rows = append(rows, row(i+1, repo, i))
	}
	jobs := &fakeJobs{rows: rows}
	g := grantFor(t, "acme/api")

	_, body := get(t, jobs, g, "/api/v1/jobs", "/api/v1/jobs?limit=1&since="+now.Add(-200*time.Hour).Format(time.RFC3339))
	first, next := leasesOf(t, body)
	if !slices.Equal(first, []string{lease(1)}) || next == "" {
		t.Fatalf("first page %v, next %q", first, next)
	}

	_, body = get(t, jobs, g, "/api/v1/jobs", "/api/v1/jobs?limit=1&since="+now.Add(-200*time.Hour).Format(time.RFC3339)+
		"&cursor="+next)
	second, next := leasesOf(t, body)
	if !slices.Equal(second, []string{lease(2)}) || next == "" {
		t.Fatalf("second page %v, next %q", second, next)
	}

	_, body = get(t, jobs, g, "/api/v1/jobs", "/api/v1/jobs?limit=5&since="+now.Add(-200*time.Hour).Format(time.RFC3339)+
		"&cursor="+next)
	third, next := leasesOf(t, body)
	if len(third) != 0 || next == "" {
		t.Fatalf("a scan through 5000 rows nobody may see answered %v, next %q; want an empty page that "+
			"says to go on", third, next)
	}

	_, body = get(t, jobs, g, "/api/v1/jobs", "/api/v1/jobs?limit=5&since="+now.Add(-200*time.Hour).Format(time.RFC3339)+
		"&cursor="+next)
	last, next := leasesOf(t, body)
	if !slices.Equal(last, []string{lease(7000)}) || next != "" {
		t.Fatalf("the last page %v, next %q; want the oldest visible job and the end", last, next)
	}
}

// A PARAMETER GIVEN AND NOT UNDERSTOOD IS REFUSED, never read as none, and
// nothing is read for it.
func TestAListRefusesWhatItDoesNotUnderstand(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{rows: []alloc.JobSummary{row(1, "acme/api", 1)}}
	g := grantFor(t, "acme/api")
	for _, query := range []string{
		"repository=acme", "repository=", "repository=a/b/c", "workflow=acme/api", "workflow=acme/api/ci.yml@",
		"limit=0", "limit=201", "limit=x", "since=yesterday", "since=" + now.Format(time.RFC3339) + "&until=" + now.Add(-time.Hour).Format(time.RFC3339),
		"cursor=!!", "cursor=e30", "tier=a&tier=b", "page=2",
	} {
		code, body := get(t, jobs, g, "/api/v1/jobs", "/api/v1/jobs?"+query)
		if code != http.StatusBadRequest || codeOf(t, body) != api.CodeBadRequest {
			t.Errorf("%s: %d %s", query, code, body)
		}
	}
	if jobs.listed != 0 {
		t.Errorf("a refused list read the ledger %d times", jobs.listed)
	}
}

// A LIST THE LEDGER CANNOT ANSWER IS COULD-NOT-TELL, never an empty list.
func TestAListTheLedgerCannotAnswerIsUnknown(t *testing.T) {
	t.Parallel()

	code, body := get(t, &fakeJobs{err: errors.New("disk on fire")}, grantFor(t, "acme/api"), "/api/v1/jobs",
		"/api/v1/jobs")
	if code != http.StatusServiceUnavailable || codeOf(t, body) != api.CodeUnavailable ||
		strings.Contains(string(body), "disk on fire") {
		t.Errorf("%d %s", code, body)
	}
}

// ONE JOB IS ANSWERED ONLY TO WHO MAY SEE ITS REPOSITORY, without what can be
// another job's; one they may not see is answered as one that does not exist,
// and one the ledger cannot read is could-not-tell.
func TestAJobIsAnsweredOnlyToWhoMaySeeIt(t *testing.T) {
	t.Parallel()

	rec := jobrecord.Build(jobrecord.Parts{Job: alloc.JobRecord{LeaseID: lease(1), Tier: "small", Repo: "Acme/API",
		RunID: 9000, RequestID: 77, LaunchIncarnation: "inc-1", HolderIncarnation: "inc-2", GitHubRunID: 4242}})
	jobs := &fakeJobs{records: map[string]jobrecord.Record{lease(1): rec}}

	code, body := get(t, jobs, grantFor(t, "acme/api"), "/api/v1/jobs/{lease}", "/api/v1/jobs/"+lease(1))
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range jobrecord.WithheldFromReaders {
		if _, ok := got[k]; ok {
			t.Errorf("the record answers %q, which is withheld from a reader", k)
		}
	}
	if got["github_run_id"] != float64(4242) || got["lease"] != lease(1) {
		t.Errorf("record = %v", got)
	}

	for name, tc := range map[string]struct {
		jobs   *fakeJobs
		lease  string
		status int
		code   string
		reads  int
	}{
		"another repository's": {jobs, lease(1), http.StatusNotFound, api.CodeNotFound, 1},
		"one never assigned":   {&fakeJobs{}, lease(2), http.StatusNotFound, api.CodeNotFound, 1},
		"not a lease":          {&fakeJobs{}, "../../etc", http.StatusNotFound, api.CodeNotFound, 0},
		"an unreadable one":    {&fakeJobs{err: errors.New("x")}, lease(1), http.StatusServiceUnavailable, api.CodeUnavailable, 1},
	} {
		tc.jobs.reads = 0
		g := grantFor(t, "acme/web")
		code, body := get(t, tc.jobs, g, "/api/v1/jobs/{lease}", "/api/v1/jobs/"+tc.lease)
		if code != tc.status || codeOf(t, body) != tc.code || tc.jobs.reads != tc.reads {
			t.Errorf("%s: %d %s after %d reads; want %d %s after %d", name, code, body, tc.jobs.reads, tc.status,
				tc.code, tc.reads)
		}
	}
}

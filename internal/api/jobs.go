package api

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/jobrecord"
	"github.com/junioryono/billet/internal/webauth"
)

// The list's bounds.
const (
	defaultPageSize = 50
	maxPageSize     = 200
	// scanBudget is how many rows one request reads looking for jobs the caller
	// may see; past it the page is returned short, with a cursor, rather than
	// read on without end for a caller who sees little of a busy deployment.
	scanBudget = 5000
	// scanPage is how many rows one read of the ledger takes.
	scanPage = 500
	// defaultWindow is how far back a list with no since reads.
	defaultWindow = 7 * 24 * time.Hour
)

var listParameters = []Parameter{
	{Name: "repository", Description: "only this repository, owner/name, compared without case"},
	{Name: "workflow", Description: "only this workflow, owner/name/path for every ref or with @ref for one; " +
		"its owner and name compared without case"},
	{Name: "tier", Description: "only this tier"},
	{Name: "since", Description: "only jobs billet was assigned at or after this time; default seven days before until",
		Format: "date-time"},
	{Name: "until", Description: "only jobs billet was assigned before this time; default now", Format: "date-time"},
	{Name: "limit", Description: "at most this many jobs, 1 to 200; default 50", Format: "int32"},
	{Name: "cursor", Description: "where the previous page's next_cursor says to continue"},
}

// JobList is one page of the jobs the caller may see.
type JobList struct {
	Jobs []JobSummary `json:"jobs"`
	// NextCursor continues the list; empty when it is exhausted. A page shorter
	// than the limit with a cursor is one whose scan reached its budget before
	// it filled: there may be more.
	NextCursor string `json:"next_cursor"`
}

// JobSummary is one job as a list shows it. Every empty string and zero is
// "not recorded"; the times are the ledger's, RFC 3339 in UTC.
type JobSummary struct {
	Lease      string `json:"lease"`
	Tier       string `json:"tier"`
	Node       string `json:"node"`
	Repository string `json:"repository"`
	// WorkflowRef is owner/name/path@ref, as GitHub gave it.
	WorkflowRef string `json:"workflow_ref"`
	JobName     string `json:"job_name"`
	// RunID is the workflow run of the job that started; zero while none is known.
	RunID      int64  `json:"run_id"`
	RunAttempt int64  `json:"run_attempt"`
	Result     string `json:"result"`
	Conclusion string `json:"conclusion"`
	Disruption string `json:"disruption"`
	QueuedAt   string `json:"queued_at"`
	AssignedAt string `json:"assigned_at"`
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at"`
	ResultAt   string `json:"result_at"`
	VCPU       int64  `json:"vcpu"`
	// MemoryBytes is the memory the job's lease was charged.
	MemoryBytes int64        `json:"memory_bytes"`
	Cache       CacheSummary `json:"cache"`
	// Usage is what the host measured, null when no report was recorded.
	Usage *UsageSummary `json:"usage"`
}

// CacheSummary is what each cache did for the job, as the node observed it; an
// empty token was not observed.
type CacheSummary struct {
	Image   string `json:"image"`
	Actions string `json:"actions"`
	Sticky  string `json:"sticky"`
	Git     string `json:"git"`
	Bazel   string `json:"bazel"`
	Go      string `json:"go"`
	Npm     string `json:"npm"`
}

// UsageSummary is the part of a job's usage report a list shows. Unmeasured
// names the groups the host could not read, whose figures are not zeros.
type UsageSummary struct {
	Unmeasured      []string `json:"unmeasured"`
	WindowMillis    int64    `json:"window_ms"`
	CPUUserMicros   int64    `json:"cpu_user_us"`
	CPUSystemMicros int64    `json:"cpu_system_us"`
	MemoryPeakBytes int64    `json:"memory_peak_bytes"`
}

// listQuery is a list request, read and checked.
type listQuery struct {
	filter     alloc.JobFilter
	repository string
	// workflow is the workflow without its ref, and ref its @ref, empty for
	// every ref.
	workflow, ref string
	limit         int
	after         alloc.JobCursor
}

// cursorJSON is a cursor's content: where the scan stopped.
type cursorJSON struct {
	QueuedAt string `json:"q"`
	Lease    string `json:"l"`
}

// listJobs answers one page of the jobs the grant sees, newest first.
func (a *API) listJobs(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	q, err := a.readListQuery(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, err.Error())

		return
	}

	out := JobList{Jobs: []JobSummary{}}
	scope := g.Scope()
	after := q.after
	scanned := 0

	for {
		rows, err := a.jobs.List(r.Context(), q.filter, after, scanPage)
		if err != nil {
			WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "the jobs could not be read; try again")

			return
		}

		for i := range rows {
			row := &rows[i]
			scanned++
			after = row.Cursor()

			// THE CALLER'S AUTHORISATION FIRST, then their narrowing: a row they may
			// not see is skipped whatever they asked for.
			if scope.Sees(row.Repo) && q.matches(row) {
				out.Jobs = append(out.Jobs, summaryOf(row))
			}

			if len(out.Jobs) == q.limit || scanned == scanBudget {
				out.NextCursor = a.encodeCursor(after)
				if i == len(rows)-1 && len(rows) < scanPage {
					out.NextCursor = ""
				}
				WriteJSON(w, http.StatusOK, out)

				return
			}
		}

		if len(rows) < scanPage {
			WriteJSON(w, http.StatusOK, out)

			return
		}
	}
}

// matches says a row is in the repository and workflow the caller asked for,
// compared as GitHub compares names: the owner and name without case, a
// workflow's path and ref exactly.
func (q *listQuery) matches(row *alloc.JobSummary) bool {
	if q.repository != "" && !strings.EqualFold(row.Repo, q.repository) {
		return false
	}
	if q.workflow == "" {
		return true
	}

	workflow, ref, _ := strings.Cut(row.WorkflowRef, "@")
	if !sameWorkflow(workflow, q.workflow) {
		return false
	}

	return q.ref == "" || ref == q.ref
}

// sameWorkflow compares owner/name/path, the owner and name without case.
func sameWorkflow(a, b string) bool {
	ao, an, ap, okA := splitWorkflow(a)
	bo, bn, bp, okB := splitWorkflow(b)

	return okA && okB && strings.EqualFold(ao, bo) && strings.EqualFold(an, bn) && ap == bp
}

func splitWorkflow(w string) (string, string, string, bool) {
	parts := strings.SplitN(w, "/", 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", false
	}

	return parts[0], parts[1], parts[2], true
}

// readListQuery reads a list request. A parameter given at all and not
// understood is refused, never read as none.
func (a *API) readListQuery(r *http.Request) (listQuery, error) {
	v := r.URL.Query()
	for k, vals := range v {
		if len(vals) != 1 {
			return listQuery{}, errors.New("a parameter is given more than once")
		}
		if !knownListParameter(k) {
			return listQuery{}, errors.New("a parameter this list does not take is given; it takes repository, workflow, tier, since, until, limit and cursor")
		}
	}

	q := listQuery{limit: defaultPageSize}

	if s, ok := given(v, "repository"); ok {
		if !validRepository(s) {
			return listQuery{}, errors.New("repository must be owner/name")
		}
		q.repository = s
	}
	if s, ok := given(v, "workflow"); ok {
		workflow, ref, hasRef := strings.Cut(s, "@")
		if _, _, _, ok := splitWorkflow(workflow); !ok || (hasRef && ref == "") {
			return listQuery{}, errors.New("workflow must be owner/name/path, or owner/name/path@ref")
		}
		q.workflow, q.ref = workflow, ref
	}
	if s, ok := given(v, "tier"); ok {
		q.filter.Tier = s
	}

	until := a.now().UTC()
	if s, ok := given(v, "until"); ok {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return listQuery{}, errors.New("until must be an RFC 3339 time")
		}
		until = t
	}
	since := until.Add(-defaultWindow)
	if s, ok := given(v, "since"); ok {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return listQuery{}, errors.New("since must be an RFC 3339 time")
		}
		since = t
	}
	if !until.After(since) {
		return listQuery{}, errors.New("until must be after since")
	}
	q.filter.Since, q.filter.Until = since, until

	if s, ok := given(v, "limit"); ok {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > maxPageSize {
			return listQuery{}, errors.New("limit must be a number from 1 to 200")
		}
		q.limit = n
	}

	if s, ok := given(v, "cursor"); ok {
		c, err := a.decodeCursor(s)
		if err != nil {
			return listQuery{}, err
		}
		q.after = c
	}

	return q, nil
}

// given is a parameter's value and whether it was given at all, even empty.
func given(v map[string][]string, k string) (string, bool) {
	vals, ok := v[k]
	if !ok {
		return "", false
	}

	return vals[0], true
}

func knownListParameter(k string) bool {
	for _, p := range listParameters {
		if p.Name == k {
			return true
		}
	}

	return false
}

// validRepository says s is owner/name.
func validRepository(s string) bool {
	owner, name, ok := strings.Cut(s, "/")

	return ok && owner != "" && name != "" && !strings.Contains(name, "/")
}

// errBadCursor is a cursor this list did not hand out, or handed out before the
// control plane last started.
var errBadCursor = errors.New("cursor is not one this list handed out; start the list again")

// encodeCursor is a cursor as the list hands it out: sealed under this
// process's key. SEALED, NOT SIGNED: a page whose scan ran out of budget names
// the last row it read, which can be a job of a repository the caller may not
// see, and its lease and time are not theirs to read. A cursor from before a
// restart is refused, and the list is begun again.
func (a *API) encodeCursor(c alloc.JobCursor) string {
	body, err := json.Marshal(cursorJSON{QueuedAt: c.QueuedAt, Lease: c.LeaseID})
	if err != nil {
		return ""
	}

	nonce := make([]byte, a.cursors.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}

	return base64.RawURLEncoding.EncodeToString(a.cursors.Seal(nonce, nonce, body, nil))
}

func (a *API) decodeCursor(s string) (alloc.JobCursor, error) {
	sealed, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(sealed) > 512 || len(sealed) < a.cursors.NonceSize() {
		return alloc.JobCursor{}, errBadCursor
	}

	n := a.cursors.NonceSize()
	body, err := a.cursors.Open(nil, sealed[:n], sealed[n:], nil)
	if err != nil {
		return alloc.JobCursor{}, errBadCursor
	}

	var c cursorJSON
	if err := json.Unmarshal(body, &c); err != nil || c.QueuedAt == "" || c.Lease == "" {
		return alloc.JobCursor{}, errBadCursor
	}

	return alloc.JobCursor{QueuedAt: c.QueuedAt, LeaseID: c.Lease}, nil
}

func summaryOf(r *alloc.JobSummary) JobSummary {
	s := JobSummary{Lease: r.LeaseID, Tier: r.Tier, Node: r.Node, Repository: r.Repo, WorkflowRef: r.WorkflowRef,
		JobName: r.JobName, RunID: r.GitHubRunID, RunAttempt: r.RunAttempt, Result: r.Result,
		Conclusion: r.Conclusion, Disruption: r.Disruption, QueuedAt: r.QueuedAt, AssignedAt: r.AssignedAt,
		StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, ResultAt: r.ResultAt, VCPU: r.VCPU, MemoryBytes: r.Memory,
		Cache: CacheSummary{Image: string(r.Caches.ImageCache), Actions: string(r.Caches.ActionsCache),
			Sticky: string(r.Caches.Sticky), Git: string(r.Caches.Git), Bazel: string(r.Caches.Bazel),
			Go: string(r.Caches.Go), Npm: string(r.Caches.Npm)}}
	if u := r.Usage; u != nil {
		unmeasured := u.Unmeasured
		if unmeasured == nil {
			unmeasured = []string{}
		}
		s.Usage = &UsageSummary{Unmeasured: unmeasured, WindowMillis: u.WindowMillis,
			CPUUserMicros: u.CPUUserMicros, CPUSystemMicros: u.CPUSystemMicros, MemoryPeakBytes: u.MemoryPeakBytes}
	}

	return s
}

// job answers one job's record, authorised on the job's own repository. A lease
// the caller may not see is answered as one that does not exist, so a list of
// leases cannot be probed for another repository's jobs; one that could not be
// read is could-not-tell.
func (a *API) job(w http.ResponseWriter, r *http.Request, g *webauth.Grant, lease string) {
	if !validLease(lease) {
		WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")

		return
	}

	// AUTHORISED ON THE JOB'S OWN ROW, BEFORE ANYTHING ELSE OF IT IS READ: a job
	// the caller may not see answers exactly as one that does not exist, whatever
	// reading the rest of it would have met.
	scope := g.Scope()
	rec, err := a.jobs.Record(r.Context(), lease, scope.Sees)
	switch {
	case errors.Is(err, alloc.ErrLeaseNotFound), errors.Is(err, jobrecord.ErrNotAdmitted):
		WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")

		return
	case err != nil:
		WriteError(w, http.StatusServiceUnavailable, CodeUnavailable, "the job could not be read; try again")

		return
	case !scope.Sees(rec.Repository):
		WriteError(w, http.StatusNotFound, CodeNotFound, "no job you may see has that lease")

		return
	}

	body, err := rec.ForRepositoryReader()
	if err != nil {
		WriteError(w, http.StatusInternalServerError, CodeUnavailable, "the job's record could not be encoded")

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(body, '\n'))
}

// validLease says s is a lease id as billet mints them: 32 lower-case hex
// digits. Anything else names no lease, and is not read.
func validLease(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

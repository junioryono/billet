package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alerts"
	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/state"
)

// alertRecord answers GitHub's record of a run and its jobs from fields, counting
// reads and keeping what each asked for.
type alertRecord struct {
	*fakeProvisioner

	mu     sync.Mutex
	branch string
	// steps is each runner's job in every run a test reads, completed unless
	// unfinished says otherwise.
	steps      map[string][]JobStep
	unfinished bool
	err        error
	// failRuns is the runs whose record a read of fails, beside err for every run.
	failRuns  map[int64]bool
	reads     int
	asked     []string
	remaining int64
	limit     int64
}

func (g *alertRecord) WorkflowRun(_ context.Context, owner, repository string, runID int64) (WorkflowRun, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.reads++
	g.asked = append(g.asked, fmt.Sprintf("run %s/%s %d", owner, repository, runID))

	if g.failRuns[runID] {
		return WorkflowRun{}, errors.New("connection reset")
	}

	return WorkflowRun{ID: runID, HeadBranch: g.branch}, g.err
}

func (g *alertRecord) DefaultBranch(context.Context, string, string) (string, error) {
	return "main", nil
}

func (g *alertRecord) RunJobSteps(_ context.Context, owner, repository string, runID int64,
) (map[string]RunnerSteps, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.reads++
	g.asked = append(g.asked, fmt.Sprintf("jobs %s/%s %d", owner, repository, runID))

	out := map[string]RunnerSteps{}
	for runner, steps := range g.steps {
		out[runner] = RunnerSteps{Completed: !g.unfinished, Steps: steps}
	}

	return out, g.err
}

func (g *alertRecord) RESTHeadroom() (int64, int64, time.Time, bool) {
	return g.remaining, g.limit, time.Now().Add(time.Hour), g.limit > 0
}

func (g *alertRecord) readCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.reads
}

// alertStack is a real allocator over a real ledger, and the loop's own pass at a
// clock the test holds, which the ledger's writes read too, against a destination
// that records what it is sent.
type alertStack struct {
	t       *testing.T
	s       *Server
	a       *alloc.Allocator
	db      *state.DB
	record  *alertRecord
	targets map[string]Target
	sweep   *alertSweep
	now     time.Time
	got     *atomic.Int32
	bodies  chan string
}

const alertTier = "billet-4vcpu-a"

func newAlertStack(t *testing.T, rules ...config.AlertRule) *alertStack {
	t.Helper()

	db := openState(t)
	tiers := []config.Tier{tier(alertTier)}
	now := time.Now()

	// THE LEDGER'S CLOCK IS THE TEST'S, so a cooldown and a rule's first sighting are
	// decided on the clock the test moves.
	var r *alertStack
	clock := func() time.Time {
		if r == nil {
			return now
		}

		return r.now
	}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, tiers, alloc.WithClock(clock))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	got := &atomic.Int32{}
	bodies := make(chan string, 64)
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Add(1)
		bodies <- readAll(t, r)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(destination.Close)

	set := &Alerts{Destinations: map[string]AlertDestination{"hook": {
		Sender: alerts.NewSender("hook", alerts.URL(destination.URL+"/secret")), Kind: config.AlertWebhook,
	}}}
	for i := range rules {
		rule, err := alerts.NewRule(&rules[i])
		if err != nil {
			t.Fatalf("NewRule: %v", err)
		}
		set.Rules = append(set.Rules, rule)
	}

	record := &alertRecord{fakeProvisioner: &fakeProvisioner{}}

	r = &alertStack{t: t, s: New(a, nil, tiers, "owner", nil, WithAlerts(set)), a: a, db: db, record: record,
		targets: map[string]Target{alertTier: {Config: config.GitHubTarget{Name: "default", Org: "acme", InstallationID: 7},
			Provisioner: record}},
		sweep: newAlertSweep(), now: now, got: got, bodies: bodies}

	return r
}

func readAll(t *testing.T, r *http.Request) string {
	t.Helper()

	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := r.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return b.String()
		}
	}
}

// jobRow is what a test says the ledger holds about one job.
type jobRow struct {
	lease, result, disruption string
	name, repo, queued        string
	branch, tier              string
	// noRepo leaves the repository unwritten, as it is between a job's result and
	// its identity.
	noRepo bool
	run    int64
	age    time.Duration
	ran    time.Duration
}

// seed writes one job. Its start is age ago; a result arrives ran after that.
func (r *alertStack) seed(job jobRow) {
	r.t.Helper()

	if job.name == "" {
		job.name = "deploy"
	}
	if job.repo == "" && !job.noRepo {
		job.repo = "acme/api"
	}
	if job.age == 0 {
		job.age = 10 * time.Minute
	}
	if job.run == 0 {
		job.run = 31
	}
	if job.tier == "" {
		job.tier = alertTier
	}

	started := r.now.Add(-job.age)
	resultAt := ""
	if job.result != "" {
		resultAt = stamp(started.Add(job.ran))
	}

	if err := r.db.Tx(r.t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.t.Context(), `INSERT INTO job_history
			(lease_id, tier, queued_at, started_at, repo, workflow_ref, job_name, github_run_id, result, result_at,
			 github_queued_at, disruption, head_branch)
			VALUES ($1, $2, '', $3, $4, 'acme/api/.github/workflows/deploy.yml@refs/heads/main', $5, $6, $7, $8, $9, $10, $11)`,
			job.lease, job.tier, stamp(started), job.repo, job.name, job.run, job.result, resultAt, job.queued,
			job.disruption, job.branch)

		return err
	}); err != nil {
		r.t.Fatalf("seed %s: %v", job.lease, err)
	}
}

// pass is one evaluation at the stack's clock. The first one of a stack records each
// rule's first sighting at that clock, so seed a job after it.
func (r *alertStack) pass() { r.s.evaluateAlertsOnce(r.t.Context(), r.targets, r.sweep, r.now) }

// deliver is one look at the destination's queue, for what is due at the clock.
func (r *alertStack) deliver() {
	dest := r.s.alerts.Destinations["hook"]
	r.s.deliverAlertsOnce(r.t.Context(), "hook", dest.Sender, r.now)
}

func (r *alertStack) owed() []alloc.DueAlertNotice {
	r.t.Helper()

	due, err := r.a.DueAlertNotices(r.t.Context(), "hook", r.now.Add(time.Hour), 100)
	if err != nil {
		r.t.Fatalf("DueAlertNotices: %v", err)
	}

	return due
}

// owedLeases is the leases owed a notice, in the order they were owed.
func (r *alertStack) owedLeases() []string {
	r.t.Helper()

	var out []string
	for _, n := range r.owed() {
		out = append(out, n.LeaseID+":"+n.Condition)
	}

	return out
}

// marked is how many judgements the ledger holds.
func (r *alertStack) marked() int {
	r.t.Helper()

	marks, err := r.a.AlertMarks(r.t.Context(), r.now.Add(-30*24*time.Hour))
	if err != nil {
		r.t.Fatal(err)
	}

	return len(marks)
}

// outcome is what a rule's judgement of a job on a condition came to, as the ledger
// holds it, empty where it holds none: what tells an unknown from a miss.
func (r *alertStack) outcome(lease, condition string) string {
	r.t.Helper()

	var outcome string
	err := r.db.Reader().QueryRowContext(r.t.Context(),
		`SELECT outcome FROM alert_marks WHERE lease_id = $1 AND alert_condition = $2`, lease, condition).Scan(&outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		r.t.Fatalf("read the judgement of %s on %s: %v", lease, condition, err)
	}

	return outcome
}

// THE PASS'S CLOCK MOVES ON WITH THE PASS: a deadline checked after slow reads is
// checked on the clock as it is, not as the pass began.
func TestThePassClockMovesOnWithThePass(t *testing.T) {
	t.Parallel()

	sweep := newAlertSweep()
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	if got := sweep.clock(now); !got.Equal(now) {
		t.Errorf("before any pass = %s, want %s", got, now)
	}

	sweep.began = time.Now().Add(-time.Hour)
	if got := sweep.clock(now); got.Sub(now) < time.Hour || got.Sub(now) > time.Hour+time.Minute {
		t.Errorf("an hour into a pass = %s, want an hour after %s", got, now)
	}
}

// lockedBuffer is a log both a delivery and the test can use at once.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// atRule is the rule the tests use unless they say otherwise.
func atRule(mutate ...func(*config.AlertRule)) config.AlertRule {
	rule := config.AlertRule{Name: "deploys", On: config.AlertConditions{Failed: true}, Notify: []string{"hook"}, Cooldown: "1h"}
	for _, m := range mutate {
		m(&rule)
	}

	return rule
}

// started is a stack whose rules have been first seen, a minute ago.
func started(t *testing.T, rules ...config.AlertRule) *alertStack {
	t.Helper()

	r := newAlertStack(t, rules...)
	r.pass()
	r.now = r.now.Add(time.Minute)

	return r
}

// A RULE FIRES ONCE AND THEN RESPECTS ITS COOLDOWN, through the real loop and a real
// destination, with the notice saying what happened. A later pass over the same job
// sends nothing, and neither does a second failure inside the cooldown.
func TestARuleFiresOnceThenRespectsItsCooldownThroughTheLoop(t *testing.T) {
	t.Parallel()

	r := started(t, atRule())

	r.now = r.now.Add(10 * time.Minute)
	r.seed(jobRow{lease: "first", result: "failed", ran: 5 * time.Minute, age: 6 * time.Minute})
	r.now = r.now.Add(time.Minute)
	r.pass()
	r.deliver()

	if got := r.got.Load(); got != 1 {
		t.Fatalf("the destination got %d notices, want 1", got)
	}

	var notice map[string]any
	if err := json.Unmarshal([]byte(<-r.bodies), &notice); err != nil {
		t.Fatalf("decode the notice: %v", err)
	}
	for key, want := range map[string]any{"rule": "deploys", "condition": "failed", "lease": "first", "job": "deploy",
		"repository": "acme/api", "tier": alertTier, "billet_alert": float64(1)} {
		if notice[key] != want {
			t.Errorf("%s = %v, want %v", key, notice[key], want)
		}
	}

	r.pass()
	r.deliver()
	if got := r.got.Load(); got != 1 {
		t.Errorf("a second pass over the job sent %d notices in all", got)
	}

	r.seed(jobRow{lease: "second", result: "failed", ran: time.Minute, age: time.Second})
	r.now = r.now.Add(10 * time.Minute)
	r.pass()
	r.deliver()
	if got := r.got.Load(); got != 1 {
		t.Errorf("a failure inside the cooldown sent %d notices in all", got)
	}

	r.seed(jobRow{lease: "third", result: "failed", ran: time.Minute, age: time.Second})
	r.now = r.now.Add(2 * time.Hour)
	r.pass()
	r.deliver()
	if got := r.got.Load(); got != 2 {
		t.Errorf("a failure past the cooldown left %d notices in all, want 2", got)
	}
}

// A RESTART REPEATS NOTHING: a new sweep over the same ledger reads what was judged.
func TestARestartDoesNotJudgeAJobAgain(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.Cooldown = "0s" }))
	r.seed(jobRow{lease: "first", result: "failed", ran: time.Second, age: time.Second})
	r.now = r.now.Add(time.Minute)
	r.pass()
	r.deliver()

	r.sweep = newAlertSweep()
	r.pass()
	r.deliver()

	if got := r.got.Load(); got != 1 {
		t.Errorf("after a restart the destination had %d notices, want 1", got)
	}
}

// A RULE IS ABOUT JOBS FROM WHEN IT WAS FIRST SEEN: adding one pages nobody about the
// last day's failures.
func TestANewRuleIgnoresHistory(t *testing.T) {
	t.Parallel()

	r := newAlertStack(t, atRule())
	r.seed(jobRow{lease: "old", result: "failed", ran: time.Minute, age: time.Hour})

	r.pass()
	r.deliver()

	if got := r.got.Load(); got != 0 {
		t.Errorf("a job from before the rule sent %d notices", got)
	}
}

// EACH CONDITION OF A RULE COUNTS APART, as the docs promise: a failure that was not
// disrupted is a miss on `disrupted`, and must not break the failures' streak.
func TestEachConditionOfARuleCountsApart(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On = config.AlertConditions{Failed: true, Disrupted: true}
		c.InARow = 2
		c.Cooldown = "0s"
	}))

	r.now = r.now.Add(5 * time.Minute)
	r.seed(jobRow{lease: "one", result: "failed", ran: time.Second, age: 3 * time.Minute})
	r.seed(jobRow{lease: "two", result: "failed", ran: time.Second, age: 2 * time.Minute})
	r.now = r.now.Add(5 * time.Minute)
	r.pass()

	if got := r.owedLeases(); len(got) != 1 || got[0] != "two:failed" {
		t.Errorf("owed = %v, want the second failure in a row", got)
	}

	// AND ONE JOB IS NOT TWO IN A ROW: a disrupted failure is one of each.
	both := started(t, atRule(func(c *config.AlertRule) {
		c.On = config.AlertConditions{Failed: true, Disrupted: true}
		c.InARow = 2
	}))
	both.seed(jobRow{lease: "once", result: "failed", disruption: "reclaimed", ran: time.Second, age: time.Second})
	both.now = both.now.Add(5 * time.Minute)
	both.pass()
	if got := both.owedLeases(); len(got) != 0 {
		t.Errorf("one job fired a rule asking for two: %v", got)
	}
}

// A STREAK COUNTS ITS JOBS IN THE ORDER THEY RAN, however the passes fell: a success
// between two failures breaks it even when both arrive between the same two passes.
func TestAStreakCountsItsJobsInTheOrderTheyRan(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.InARow = 2
		c.Cooldown = "0s"
	}))

	r.seed(jobRow{lease: "first", result: "failed", ran: time.Second, age: 50 * time.Second})
	r.now = r.now.Add(5 * time.Minute)
	r.pass()

	// BETWEEN TWO PASSES: a success, then a failure.
	r.seed(jobRow{lease: "fixed", result: "succeeded", ran: time.Second, age: 3 * time.Minute})
	r.seed(jobRow{lease: "broke", result: "failed", ran: time.Second, age: 2 * time.Minute})
	r.pass()

	if got := r.owedLeases(); len(got) != 0 {
		t.Errorf("owed = %v, want none: a success came between the failures", got)
	}
}

// A JOB PUT OFF HOLDS THE LATER JOBS OF ITS STREAK: a failure whose branch GitHub has
// not yet given waits, and so does the success after it, so the streak still counts
// the failure before the success once the read comes back.
func TestAJobPutOffHoldsTheLaterJobsOfItsStreak(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.Match.Branch = "main"
		c.InARow = 2
		c.Cooldown = "0s"
	}))
	r.now = r.now.Add(5 * time.Minute)

	r.seed(jobRow{lease: "first", result: "failed", ran: time.Second, age: 4 * time.Minute, branch: "main"})
	r.seed(jobRow{lease: "unread", result: "failed", ran: time.Second, age: 3 * time.Minute, run: 51})
	r.seed(jobRow{lease: "fixed", result: "succeeded", ran: time.Second, age: 2 * time.Minute, branch: "main"})
	r.record.err = errors.New("connection reset")
	r.now = r.now.Add(5 * time.Minute)
	r.pass()

	if got := r.marked(); got != 1 {
		t.Fatalf("%d marks, want only the first judged: the later two wait for the unread one", got)
	}

	r.record.err = nil
	r.record.branch = "main"
	r.pass()

	if got := r.owedLeases(); len(got) != 1 || got[0] != "unread:failed" {
		t.Errorf("owed = %v, want the second failure in a row, counted before the success", got)
	}
}

// A JOB NOTHING COULD EVER READ ABOUT IS UNKNOWN AT ONCE, and holds nothing back: its
// tier is gone from the config, so no request for it can start a clock.
func TestAJobNothingCanReadIsUnknownAtOnce(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.Match.Branch = "main"
		c.Cooldown = "0s"
	}))
	r.record.branch = "main"
	r.now = r.now.Add(5 * time.Minute)

	r.seed(jobRow{lease: "orphan", result: "failed", ran: time.Second, age: 2 * time.Minute, tier: "removed-tier"})
	r.seed(jobRow{lease: "later", result: "failed", ran: time.Second, age: time.Minute})
	r.now = r.now.Add(5 * time.Minute)
	r.pass()

	if got := r.marked(); got != 2 {
		t.Errorf("%d marks, want the orphan judged unknown and the later job judged", got)
	}
	if got := r.outcome("orphan", "failed"); got != "unknown" {
		t.Errorf("orphan was judged %q, want unknown, which moves no streak", got)
	}
	if got := r.owedLeases(); len(got) != 1 || got[0] != "later:failed" {
		t.Errorf("owed = %v, want the later job, held back by nothing", got)
	}
}

// A RUNNING JOB HOLDS NOTHING BACK: one still running cannot be out of order, and one
// on a branch the ledger shows the rule does not name is not its job at all. Neither
// keeps another's disruption from being told at once.
func TestARunningJobHoldsBackNoDisruption(t *testing.T) {
	t.Parallel()

	for name, earlier := range map[string]jobRow{
		"still running, undisrupted": {lease: "earlier", age: 20 * time.Second, branch: "main"},
		"on another branch":          {lease: "earlier", age: 20 * time.Second, branch: "feature"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := started(t, atRule(func(c *config.AlertRule) {
				c.On = config.AlertConditions{Disrupted: true}
				c.Match.Branch = "main"
			}))
			r.seed(earlier)
			r.seed(jobRow{lease: "disrupted", disruption: "guest-absent", age: 10 * time.Second, branch: "main"})
			r.pass()

			if got := r.owedLeases(); len(got) != 1 || got[0] != "disrupted:disrupted" {
				t.Errorf("owed = %v, want the disruption told at once", got)
			}
		})
	}
}

// A LEASE A DISRUPTION ARCHIVED BEFORE GITHUB SPOKE is told at once, and is not taken
// for a job still running long.
func TestAnArchivedDisruptionIsToldAtOnce(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On = config.AlertConditions{Disrupted: true, RunningLongerThan: "1m"}
	}))
	r.seed(jobRow{lease: "gone", disruption: "guest-absent", age: 30 * time.Second})
	if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_history SET finished_at = $1 WHERE lease_id = 'gone'`, stamp(r.now))

		return err
	}); err != nil {
		t.Fatal(err)
	}

	r.now = r.now.Add(time.Hour)
	r.pass()

	if got := r.owedLeases(); len(got) != 1 || got[0] != "gone:disrupted" {
		t.Errorf("owed = %v, want the disruption alone", got)
	}
}

// A JOB GITHUB STOPPED OFFERING IS TOLD WHEN BILLET DECIDES IT (#911), once, though it
// never started: a job that ran is not one, and one decided before the rule was first
// seen is not its news.
func TestAStrandedJobIsToldWhenDecided(t *testing.T) {
	t.Parallel()

	// NO COOLDOWN, so only the judgement itself keeps a second pass from telling it again.
	r := started(t, atRule(func(c *config.AlertRule) {
		c.On, c.Cooldown = config.AlertConditions{Stranded: true}, "0s"
	}))
	r.stranded("missed", r.now)
	r.stranded("before", r.now.Add(-time.Hour))
	r.seed(jobRow{lease: "ran", result: "succeeded", ran: 10 * time.Second, age: 30 * time.Second})

	r.pass()
	r.now = r.now.Add(2 * time.Hour)
	r.pass()

	if got := r.owedLeases(); len(got) != 1 || got[0] != "missed:stranded" {
		t.Fatalf("owed = %v, want the stranded job alone, once", got)
	}
	if got := r.outcome("ran", "stranded"); got != string(alloc.AlertMiss) {
		t.Fatalf("the job that ran came to %q on stranded, want a miss", got)
	}
}

// stranded seeds a launch billet decided stranded at decided.
func (r *alertStack) stranded(lease string, decided time.Time) {
	r.t.Helper()

	if err := r.db.Tx(r.t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(r.t.Context(), `INSERT INTO job_history
			(lease_id, tier, queued_at, finished_at, repo, workflow_ref, job_name, run_id, failure_reason,
			 stranded, stranded_at)
			VALUES ($1, $2, $3, $3, 'acme/api', 'acme/api/.github/workflows/deploy.yml@refs/heads/main', 'deploy',
			        31, 'billet:launch-failed', 'stranded', $3)`, lease, alertTier, stamp(decided))

		return err
	}); err != nil {
		r.t.Fatalf("seed %s: %v", lease, err)
	}
}

// A STRANDED JOB COUNTS IN NO STREAK: each decision is told on its own, whatever the
// rule's in_a_row, since a streak would have to order decisions against the jobs that
// ran across lists read apart.
func TestAStrandedJobCountsInNoStreak(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On, c.InARow, c.Cooldown = config.AlertConditions{Stranded: true}, 2, "0s"
	}))
	r.stranded("missed", r.now)

	r.pass()

	if got := r.owedLeases(); len(got) != 1 || got[0] != "missed:stranded" {
		t.Fatalf("owed = %v, want the one stranded job told though the rule counts two in a row", got)
	}
}

// NOTHING PUT OFF HOLDS A STRANDED JOB BACK: a pass that holds the job's streak, as a
// judgement the ledger failed to take leaves it, holds a stranded job not at all, since
// it counts in no streak.
func TestAStrandedJobIsNotHeldByAStreakPutOff(t *testing.T) {
	t.Parallel()

	rule := atRule(func(c *config.AlertRule) { c.On, c.Cooldown = config.AlertConditions{Stranded: true}, "0s" })
	r := started(t, rule)
	r.stranded("missed", r.now)

	rows, err := r.a.StrandedAlertJobs(t.Context(), r.now.Add(-time.Hour), alloc.AlertCursor{}, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("StrandedAlertJobs = %+v, %v", rows, err)
	}
	job := alertJob(&rows[0])
	parsed := &r.s.alerts.Rules[0]
	pass := &alertPass{spent: map[string]int{}, budgets: installationBudgets(r.targets),
		steps: map[rerunRun]map[string]RunnerSteps{}, failed: map[rerunRun]error{},
		unbranched: map[rerunRun]error{},
		deferred:   map[string]bool{parsed.Name + "\x00" + job.Key(alerts.Stranded): true}}

	r.s.judgeAll(t.Context(), &rows[0], false, r.targets, r.sweep, pass, r.now)

	if got := r.owedLeases(); len(got) != 1 || got[0] != "missed:stranded" {
		t.Fatalf("owed = %v, want the stranded job told though its streak was put off", got)
	}
}

// A STRANDED JOB IS JUDGED FIRST, so the jobs that ran never spend the share of reads
// its branch needs: one pass with three of them waiting for their branches tells it.
func TestAStrandedJobIsJudgedBeforeTheJobsThatRan(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On, c.Cooldown, c.Match.Branch = config.AlertConditions{Failed: true, Stranded: true}, "0s", "main"
	}))
	r.record.branch = "main"
	for i, run := range []int64{41, 42, 43} {
		r.seed(jobRow{lease: fmt.Sprintf("ran-%d", i), result: "failed", ran: time.Second, age: 30 * time.Second,
			run: run})
	}
	r.stranded("missed", r.now)
	r.now = r.now.Add(alertSettledAfter + time.Second)

	r.pass()

	owed := r.owedLeases()
	if !slices.Contains(owed, "missed:stranded") {
		t.Fatalf("owed = %v, want the stranded job told in the first pass", owed)
	}
}

// STRANDED JOBS READ FROM A SHARE OF THEIR OWN, so three of them needing their
// branches leave a job that failed its read in the same pass.
func TestStrandedReadsLeaveTheOthersTheirShare(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On, c.Cooldown, c.Match.Branch = config.AlertConditions{Failed: true, Stranded: true}, "0s", "main"
	}))
	r.record.branch = "main"
	for i, run := range []int64{61, 62, 63} {
		lease := fmt.Sprintf("stranded-%d", i)
		r.stranded(lease, r.now)
		if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE job_history SET run_id = $1 WHERE lease_id = $2`, run, lease)

			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	r.seed(jobRow{lease: "failed", result: "failed", ran: time.Second, age: 30 * time.Second, run: 70})
	r.now = r.now.Add(alertSettledAfter + time.Second)

	r.pass()

	if owed := r.owedLeases(); !slices.Contains(owed, "failed:failed") {
		t.Fatalf("owed = %v, want the failed job told beside the stranded ones' reads", owed)
	}
}

// STRANDED JOBS GITHUB CANNOT BE READ ABOUT KEEP NONE WAITING: the one tried longest
// ago goes first, so a readable one behind them is told within a few passes.
func TestUnreadableStrandedJobsKeepNoneWaiting(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On, c.Cooldown, c.Match.Branch = config.AlertConditions{Stranded: true}, "0s", "main"
	}))
	r.record.branch = "main"
	r.record.failRuns = map[int64]bool{81: true, 82: true}
	for i, run := range []int64{81, 82, 83} {
		lease := fmt.Sprintf("stranded-%d", run)
		r.stranded(lease, r.now.Add(time.Duration(i)*time.Second))
		if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE job_history SET run_id = $1 WHERE lease_id = $2`, run, lease)

			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	for range 3 {
		r.pass()
		r.now = r.now.Add(time.Minute)
	}

	if owed := r.owedLeases(); !slices.Contains(owed, "stranded-83:stranded") {
		t.Fatalf("owed = %v, want the readable stranded job told behind two that could not be read", owed)
	}
}

// A JOB THAT RAN IS A MISS ON STRANDED WITHOUT A READ OF GITHUB: ordinary jobs never
// spend the share of reads a stranded job's branch needs.
func TestAJobThatRanCostsAStrandedRuleNoRead(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On, c.Cooldown, c.Match.Branch = config.AlertConditions{Stranded: true}, "0s", "main"
	}))
	r.seed(jobRow{lease: "ran", result: "failed", ran: time.Second, age: 30 * time.Second})

	r.pass()

	if got := r.record.readCount(); got != 0 {
		t.Fatalf("a job that ran cost the stranded rule %d reads of GitHub", got)
	}
	if got := r.outcome("ran", "stranded"); got != string(alloc.AlertMiss) {
		t.Fatalf("the job that ran came to %q, want a miss", got)
	}
}

// THE STRANDED JOBS ARE READ ON PAST A PAGE: one decided after a page of others is told
// in its turn.
func TestStrandedJobsAreReadOnPastAPage(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On, c.Cooldown = config.AlertConditions{Stranded: true}, "0s"
	}))
	r.sweep.rows = 1
	for i, lease := range []string{"first", "second", "third"} {
		r.stranded(lease, r.now.Add(time.Duration(i)*time.Second))
	}

	for range 4 {
		r.pass()
		r.now = r.now.Add(time.Minute)
	}

	if got := r.owedLeases(); len(got) != 3 {
		t.Fatalf("owed = %v, want all three stranded jobs told a page at a time", got)
	}
}

// A JOB ON A BRANCH THE LEDGER SHOWS THE RULE DOES NOT NAME is not its job, and holds
// nothing back even while it cannot be judged: a wait with no queue time yet on
// another branch does not keep a wait on the rule's own branch waiting with it.
func TestAJobOnAnotherBranchHoldsNothingBack(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On = config.AlertConditions{WaitedLongerThan: "10m"}
		c.Match.Branch = "main"
	}))
	r.now = r.now.Add(5 * time.Minute)
	r.seed(jobRow{lease: "feature", result: "succeeded", ran: time.Second, age: 2 * time.Minute, branch: "feature"})
	r.seed(jobRow{lease: "main", result: "succeeded", ran: time.Second, age: time.Minute, branch: "main",
		queued: stamp(r.now.Add(-time.Hour))})
	r.now = r.now.Add(5 * time.Minute)
	r.pass()

	if got := r.owedLeases(); len(got) != 1 || got[0] != "main:waited-long" {
		t.Errorf("owed = %v, want the wait on main told now", got)
	}
}

// AN HOUR AFTER GITHUB WAS FIRST ASKED IT IS UNKNOWN, whatever the budget does after:
// an installation sitting at its reserve does not hold a job, or its streak, for ever.
func TestTheHourRunsOutAfterAnAskWhateverTheBudget(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.Match.Branch = "main" }))
	r.record.err = errors.New("connection reset")
	r.now = r.now.Add(5 * time.Minute)
	r.seed(jobRow{lease: "asked", result: "failed", ran: time.Second, age: time.Second})
	r.now = r.now.Add(5 * time.Minute)
	r.pass()
	if got := r.record.readCount(); got != 1 {
		t.Fatalf("%d reads, want the one ask", got)
	}

	r.record.remaining, r.record.limit = 100, 5000
	r.now = r.now.Add(alertReadWindow + time.Minute)
	r.pass()

	if got := r.marked(); got != 1 {
		t.Errorf("%d marks, want the job judged unknown an hour after it was asked", got)
	}
	if got := r.outcome("asked", "failed"); got != "unknown" {
		t.Errorf("asked was judged %q, want unknown, which moves no streak", got)
	}
}

// A JOB NEVER ASKED ABOUT IS JUDGED UNKNOWN BEFORE IT LEAVES THE READ, and logged, so
// an installation that never has a read to spare cannot let it age out unseen.
func TestAJobNeverAskedIsUnknownBeforeItLeavesTheRead(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.Match.Branch = "main" }))
	r.record.remaining, r.record.limit = 100, 5000
	r.now = r.now.Add(5 * time.Minute)
	r.seed(jobRow{lease: "starved", result: "failed", ran: time.Second, age: time.Second})

	r.now = r.now.Add(time.Hour)
	r.pass()
	if got := r.marked(); got != 0 {
		t.Fatalf("%d marks an hour in, want it still waiting for a read", got)
	}

	// INSIDE THE MARGIN, well before the read's own edge.
	r.now = r.now.Add(alertEndedWindow - alertLeaveMargin + time.Minute - alertReadWindow)
	r.pass()
	if got := r.marked(); got != 1 || r.record.readCount() != 0 {
		t.Errorf("%d marks and %d reads near the end of the read, want it judged unknown unread", got,
			r.record.readCount())
	}
	if got := r.outcome("starved", "failed"); got != "unknown" {
		t.Errorf("starved was judged %q, want unknown, which moves no streak", got)
	}
}

// A WAIT GITHUB NEVER GAVE A QUEUE TIME FOR IS RECORDED AS UNKNOWN just before the job
// leaves the read, as late as the queue-time sweep's answer could still come, so one
// that arrives later cannot judge it, out of order.
func TestAWaitNeverKnownIsRecordedUnknown(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.On = config.AlertConditions{WaitedLongerThan: "10m"} }))
	r.now = r.now.Add(5 * time.Minute)
	r.seed(jobRow{lease: "unwaited", result: "succeeded", ran: time.Second, age: time.Second})

	r.now = r.now.Add(alertReadWindow + time.Minute)
	r.pass()
	if got := r.marked(); got != 0 {
		t.Fatalf("%d marks an hour in, want it still waiting for the queue time", got)
	}

	r.now = r.now.Add(alertEndedWindow - alertLeaveMargin - alertReadWindow)
	r.pass()
	if got := r.marked(); got != 1 {
		t.Errorf("%d marks just before it leaves the read, want the unknown wait recorded", got)
	}
	if got := r.outcome("unwaited", "waited-long"); got != "unknown" {
		t.Errorf("unwaited was judged %q, want unknown, which moves no streak", got)
	}
}

// A RUNNING JOB WAITS FOR A PASS THAT READ EVERY ENDED JOB: one not yet read could come
// before it and break the streak it would add to. A pass reads on, page by page, so a
// job held at the cursor keeps no running job waiting; only more pages than a pass
// reads do, until a pass reads to the end.
func TestARunningJobWaitsForTheEndedJobsToBeRead(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On = config.AlertConditions{RunningLongerThan: "1m"}
		c.Match.Job = "run*"
	}))
	r.sweep.rows = 1
	r.now = r.now.Add(30 * time.Minute)
	for i := range alertEndedPages + 2 {
		r.seed(jobRow{lease: fmt.Sprintf("ended-%02d", i), result: "succeeded", ran: time.Second,
			age: time.Duration(25-i) * time.Minute, name: fmt.Sprintf("other-%d", i)})
	}
	r.seed(jobRow{lease: "running", age: 2 * time.Minute, name: "run"})
	r.now = r.now.Add(5 * time.Minute)

	r.pass()
	if got := r.owedLeases(); len(got) != 0 {
		t.Fatalf("owed %v with more ended pages than a pass reads", got)
	}

	r.pass()
	if got := r.owedLeases(); len(got) != 1 || got[0] != "running:running-long" {
		t.Errorf("owed = %v, want the running job once the ended jobs were read", got)
	}

	// A JOB HELD AT THE CURSOR does not keep the running ones waiting.
	held := started(t, atRule(func(c *config.AlertRule) {
		c.On = config.AlertConditions{RunningLongerThan: "1m", Failed: true}
		c.Match.Branch = "main"
	}))
	held.record.err = errors.New("connection reset")
	held.sweep.rows = 1
	held.now = held.now.Add(30 * time.Minute)
	held.seed(jobRow{lease: "unread", result: "failed", ran: time.Second, age: 10 * time.Minute, name: "x"})
	for i := range 3 {
		held.seed(jobRow{lease: fmt.Sprintf("after-%d", i), result: "succeeded", ran: time.Second,
			age: time.Duration(9-i) * time.Minute, name: fmt.Sprintf("y-%d", i), branch: "main"})
	}
	held.seed(jobRow{lease: "running", age: 2 * time.Minute, name: "run", branch: "main"})
	held.now = held.now.Add(5 * time.Minute)
	held.pass()
	if got := held.owedLeases(); len(got) != 1 || got[0] != "running:running-long" {
		t.Errorf("owed = %v, want the running job judged past the job held at the cursor", got)
	}
}

// A SCAN THE CURSOR CANNOT FOLLOW IS CARRIED ON BY THE NEXT PASS: with the cursor held at
// its first job, more pages than a pass reads would otherwise be read again from the
// same place for ever, and the running jobs never judged.
func TestAScanHeldAtItsFirstJobIsCarriedOn(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On = config.AlertConditions{RunningLongerThan: "1m", Failed: true}
		c.Match.Branch = "main"
	}))
	r.record.err = errors.New("connection reset")
	r.sweep.rows = 1
	r.now = r.now.Add(30 * time.Minute)
	r.seed(jobRow{lease: "held", result: "failed", ran: time.Second, age: 25 * time.Minute, name: "held"})
	for i := range alertEndedPages + 1 {
		r.seed(jobRow{lease: fmt.Sprintf("after-%02d", i), result: "succeeded", ran: time.Second,
			age: time.Duration(24-i) * time.Minute, name: fmt.Sprintf("other-%d", i), branch: "main"})
	}
	// A LATER JOB OF THE HELD JOB'S STREAK, on the carried pass's page: still held.
	r.seed(jobRow{lease: "same-streak", result: "failed", ran: time.Second, age: 12 * time.Minute, name: "held",
		branch: "main"})
	r.seed(jobRow{lease: "running", age: 2 * time.Minute, name: "run", branch: "main"})
	r.now = r.now.Add(5 * time.Minute)

	r.pass()
	if got := r.owedLeases(); len(got) != 0 {
		t.Fatalf("owed %v before the scan reached the end", got)
	}

	r.pass()
	if got := r.owedLeases(); len(got) != 1 || got[0] != "running:running-long" {
		t.Errorf("owed = %v, want the running job once the carried scan reached the end", got)
	}
	if got := r.outcome("same-streak", "failed"); got != "" {
		t.Errorf("a later job of a held streak was judged %q on the carried pass", got)
	}

	// THE HELD JOB IS STILL BEHIND THE CURSOR, so once GitHub answers it is judged,
	// and then the job of its streak after it.
	r.record.err, r.record.branch = nil, "main"
	r.pass()
	r.pass()
	if got := r.outcome("held", "failed"); got == "" {
		t.Error("the held job was never judged: the cursor passed it")
	}
	if got := r.outcome("same-streak", "failed"); got != "hit" {
		t.Errorf("the job after it = %q, want it judged in its turn", got)
	}
}

// A CARRIED SCAN GOES ON AFTER THE LAST RESULT OLD ENOUGH, not after a newer one: a
// result stamped before that one and committed after the read is read in its turn.
func TestACarriedScanGoesOnAfterTheLastLandedResult(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.Cooldown = "0s" }))
	r.sweep.rows = 2
	r.now = r.now.Add(time.Hour)
	for i := range 2*alertEndedPages - 1 {
		r.seed(jobRow{lease: fmt.Sprintf("old-%02d", i), result: "succeeded", ran: 0,
			age: time.Duration(40-i) * time.Minute, name: fmt.Sprintf("old-%d", i)})
	}
	r.seed(jobRow{lease: "recent-1", result: "succeeded", ran: 0, age: 20 * time.Second, name: "recent-1"})
	r.seed(jobRow{lease: "recent-2", result: "succeeded", ran: 0, age: 10 * time.Second, name: "recent-2"})

	r.pass()

	if !r.sweep.scanning || r.sweep.scan.LeaseID != fmt.Sprintf("old-%02d", 2*alertEndedPages-2) {
		t.Errorf("the scan carries on after %q (scanning %v), want the last result old enough",
			r.sweep.scan.LeaseID, r.sweep.scanning)
	}
}

// A CYCLE OF SCANS ENDS WHERE IT BEGAN, however fast results arrive behind it: a scan
// that chased them would never judge a running job.
func TestACycleOfScansEndsWhereItBegan(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On = config.AlertConditions{RunningLongerThan: "1m"}
		c.Match.Job = "run*"
	}))
	r.sweep.rows = 1
	r.now = r.now.Add(time.Hour)
	for i := range alertEndedPages + 2 {
		r.seed(jobRow{lease: fmt.Sprintf("before-%02d", i), result: "succeeded", ran: 0,
			age: time.Duration(50-i) * time.Minute, name: fmt.Sprintf("before-%d", i)})
	}
	r.seed(jobRow{lease: "running", age: 5 * time.Minute, name: "run"})
	r.pass()
	if !r.sweep.scanning {
		t.Fatal("the first pass read to the end; the test needs it to carry its scan")
	}

	// MORE THAN A PASS READS ARRIVE BEFORE THE NEXT PASS, after the cycle began.
	r.now = r.now.Add(time.Minute)
	for i := range 2 * alertEndedPages {
		r.seed(jobRow{lease: fmt.Sprintf("after-%02d", i), result: "succeeded", ran: 0,
			age: time.Duration(59-i) * time.Second, name: fmt.Sprintf("after-%d", i)})
	}
	r.pass()

	if got := r.owedLeases(); len(got) != 1 || got[0] != "running:running-long" {
		t.Errorf("owed = %v, want the running job judged at the end of the cycle", got)
	}
}

// A PASS THAT CARRIES ITS SCAN STILL PRUNES, so what is past its retention does not
// pile up while a backlog is read.
func TestAPassThatCarriesItsScanStillPrunes(t *testing.T) {
	t.Parallel()

	r := started(t, atRule())
	r.sweep.rows = 1
	r.now = r.now.Add(time.Hour)
	for i := range alertEndedPages + 2 {
		r.seed(jobRow{lease: fmt.Sprintf("job-%02d", i), result: "succeeded", ran: 0,
			age: time.Duration(50-i) * time.Minute, name: fmt.Sprintf("job-%d", i)})
	}
	r.now = r.now.Add(alertPruneEvery)
	r.pass()

	if !r.sweep.scanning {
		t.Fatal("the pass read to the end; the test needs it to carry its scan")
	}
	if !r.sweep.lastPrune.Equal(r.now) {
		t.Errorf("last pruned at %s, want this pass, at %s", r.sweep.lastPrune, r.now)
	}
}

// A JOB WHOSE REPOSITORY IS NOT WRITTEN YET WAITS FOR IT: the identity lands after the
// result, and a job with none yet is not one nothing could ever read about.
func TestAJobWithNoRepositoryYetWaitsForIt(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.Match.Branch = "main" }))
	r.record.branch = "main"
	r.now = r.now.Add(5 * time.Minute)
	r.seed(jobRow{lease: "nameless", result: "failed", ran: time.Second, age: time.Second, noRepo: true})
	r.now = r.now.Add(5 * time.Minute)
	r.pass()
	if got := r.marked(); got != 0 {
		t.Fatalf("%d marks before the repository was written, want it waiting", got)
	}

	if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_history SET repo = 'acme/api' WHERE lease_id = 'nameless'`)

		return err
	}); err != nil {
		t.Fatal(err)
	}
	r.pass()
	if got := r.owedLeases(); len(got) != 1 || got[0] != "nameless:failed" {
		t.Errorf("owed = %v, want the job judged once its repository was written", got)
	}
}

// A JOB'S LAST HOURS IN THE READ DO NOT CUT ITS HOUR SHORT: one first asked late gets
// until the earlier of an hour after the ask and the margin before it leaves.
func TestALateFirstAskStillGetsItsTime(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.Match.Branch = "main" }))
	r.record.err = errors.New("connection reset")
	r.now = r.now.Add(5 * time.Minute)
	r.seed(jobRow{lease: "late", result: "failed", ran: time.Second, age: time.Second})

	// FIRST ASKED LATE ENOUGH that the read's own deadline comes before its hour does.
	first := alertEndedWindow - alertLeaveMargin - 45*time.Minute
	r.now = r.now.Add(first)
	r.pass()
	if got := r.marked(); got != 0 {
		t.Fatalf("%d marks on the first ask, want it still waiting", got)
	}

	r.now = r.now.Add(alertEndedWindow - alertLeaveMargin - first - 5*time.Minute)
	r.pass()
	if got := r.marked(); got != 0 {
		t.Fatalf("%d marks before its deadline, want it still waiting", got)
	}

	r.now = r.now.Add(10 * time.Minute)
	r.pass()
	if got := r.marked(); got != 1 {
		t.Errorf("%d marks past its deadline, want it judged unknown", got)
	}
	if got := r.outcome("late", "failed"); got != "unknown" {
		t.Errorf("late was judged %q, want unknown, which moves no streak", got)
	}
}

// A REPOSITORY NEVER WRITTEN IS WAITED FOR AN HOUR, not the job's whole time in the
// read: it is written within moments of the job's result.
func TestARepositoryNeverWrittenIsWaitedForAnHour(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.Match.Branch = "main" }))
	r.now = r.now.Add(5 * time.Minute)
	r.seed(jobRow{lease: "nameless", result: "failed", ran: time.Second, age: time.Second, noRepo: true})

	r.now = r.now.Add(alertReadWindow - time.Minute)
	r.pass()
	if got := r.marked(); got != 0 {
		t.Fatalf("%d marks within the hour, want it waiting", got)
	}

	r.now = r.now.Add(2 * time.Minute)
	r.pass()
	if got := r.marked(); got != 1 {
		t.Errorf("%d marks past the hour, want it judged unknown", got)
	}
	if got := r.outcome("nameless", "failed"); got != "unknown" {
		t.Errorf("nameless was judged %q, want unknown, which moves no streak", got)
	}
}

// AN ARCHIVED LEASE LEAVES THE READ WITH ITS ARCHIVING, so its deadline is that, not its
// start's: a disruption on it never asked about is judged unknown before it goes.
func TestAnArchivedLeaseIsJudgedBeforeItsArchivingAgesOut(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On = config.AlertConditions{Disrupted: true}
		c.Match.Branch = "main"
	}))
	r.record.remaining, r.record.limit = 100, 5000
	r.now = r.now.Add(5 * time.Minute)
	r.seed(jobRow{lease: "archived", disruption: "guest-absent", age: time.Second})
	if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_history SET finished_at = $1 WHERE lease_id = 'archived'`, stamp(r.now))

		return err
	}); err != nil {
		t.Fatal(err)
	}

	r.now = r.now.Add(time.Hour)
	r.pass()
	if got := r.marked(); got != 0 {
		t.Fatalf("%d marks an hour after its archiving, want it waiting for a read", got)
	}

	r.now = r.now.Add(alertEndedWindow - alertLeaveMargin - time.Hour + time.Minute)
	r.pass()
	if got := r.marked(); got != 1 {
		t.Errorf("%d marks near the end of its archiving's window, want it judged unknown", got)
	}
	if got := r.outcome("archived", "disrupted"); got != "unknown" {
		t.Errorf("archived was judged %q, want unknown, which moves no streak", got)
	}
}

// A RUNNING JOB NEVER ASKED ABOUT IS JUDGED UNKNOWN BEFORE IT LEAVES ITS WINDOW, so an
// installation never with a read to spare does not let it age out unseen.
func TestARunningJobNeverAskedIsUnknownBeforeItsWindowEnds(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.On = config.AlertConditions{RunningLongerThan: "1h"}
		c.Match.Branch = "main"
	}))
	r.record.remaining, r.record.limit = 100, 5000
	r.now = r.now.Add(5 * time.Minute)
	r.seed(jobRow{lease: "forever", age: time.Second})

	r.now = r.now.Add(2 * time.Hour)
	r.pass()
	if got := r.marked(); got != 0 {
		t.Fatalf("%d marks with days left, want it waiting for a read", got)
	}

	r.now = r.now.Add(alertRunningWindow - 2*time.Hour - time.Minute)
	r.pass()
	if got := r.marked(); got != 1 {
		t.Errorf("%d marks at the end of its window, want it judged unknown", got)
	}
	if got := r.outcome("forever", "running-long"); got != "unknown" {
		t.Errorf("forever was judged %q, want unknown, which moves no streak", got)
	}
}

// THE CURSOR PASSES ONLY A RESULT OLD ENOUGH that no earlier one can still land: a
// result stamped before another's but committed after it is still read.
func TestTheCursorWaitsForResultsStillLanding(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.Cooldown = "0s" }))
	r.now = r.now.Add(5 * time.Minute)

	r.seed(jobRow{lease: "newer", result: "failed", ran: 0, age: 30 * time.Second, name: "newer"})
	r.pass()

	r.seed(jobRow{lease: "older", result: "failed", ran: 0, age: 40 * time.Second, name: "older"})
	r.pass()

	if got := r.marked(); got != 2 {
		t.Errorf("%d marks, want the result that landed late judged too", got)
	}
}

// A RUNNING JOB FIRES AS IT PASSES THE DURATION, while it runs, and once.
func TestARunningJobFiresWhileItRuns(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.On = config.AlertConditions{RunningLongerThan: "1h"} }))
	r.seed(jobRow{lease: "slow", age: 30 * time.Second})

	r.pass()
	if due := r.owed(); len(due) != 0 {
		t.Fatalf("owed %d before the duration", len(due))
	}

	r.now = r.now.Add(time.Hour)
	r.pass()
	r.pass()
	if due := r.owed(); len(due) != 1 || due[0].Condition != "running-long" || due[0].LeaseID != "slow" {
		t.Errorf("owed = %+v, want one notice", due)
	}
}

// A QUEUE TIME NOBODY HAS RECORDED IS NEITHER LONG NOR SHORT, until it is recorded.
func TestAWaitIsJudgedOnceItIsKnown(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.On = config.AlertConditions{WaitedLongerThan: "10m"} }))
	r.seed(jobRow{lease: "waited", result: "succeeded", ran: time.Second, age: time.Second})

	r.pass()
	if due := r.owed(); len(due) != 0 {
		t.Fatalf("owed %d with no queue time", len(due))
	}

	queued := stamp(r.now.Add(-time.Hour))
	if err := r.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_history SET github_queued_at = $1 WHERE lease_id = 'waited'`, queued)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	r.pass()
	if due := r.owed(); len(due) != 1 || due[0].Condition != "waited-long" {
		t.Errorf("owed = %+v", due)
	}
}

// A RULE THAT NAMES NEITHER ASKS GITHUB NOTHING. A rule naming a branch takes it from
// the ledger where the queue-time sweep recorded it, reads each run once where it did
// not, and counts a job on another branch as not its job, which breaks no streak.
func TestABranchNarrowsTheRuleFromTheLedgerOrOneReadARun(t *testing.T) {
	t.Parallel()

	plain := started(t, atRule())
	plain.seed(jobRow{lease: "any", result: "failed", ran: time.Second, age: time.Second})
	plain.pass()
	if got := plain.record.readCount(); got != 0 {
		t.Errorf("a rule naming neither read GitHub %d times", got)
	}

	branchRule := atRule(func(c *config.AlertRule) {
		c.Match.Branch = "main"
		c.InARow = 2
		c.Cooldown = "0s"
	})

	ledger := started(t, branchRule)
	ledger.now = ledger.now.Add(5 * time.Minute)
	ledger.seed(jobRow{lease: "recorded", result: "failed", ran: time.Second, age: 2 * time.Minute, branch: "main"})
	ledger.seed(jobRow{lease: "also", result: "failed", ran: time.Second, age: time.Minute, branch: "main"})
	ledger.now = ledger.now.Add(5 * time.Minute)
	ledger.pass()
	if got := ledger.record.readCount(); got != 0 {
		t.Errorf("a branch the ledger holds was read from GitHub %d times", got)
	}
	if got := ledger.owedLeases(); len(got) != 1 || got[0] != "also:failed" {
		t.Errorf("owed = %v", got)
	}

	r := started(t, branchRule)
	r.record.branch = "main"
	r.now = r.now.Add(5 * time.Minute)
	r.seed(jobRow{lease: "one", result: "failed", ran: time.Second, age: 3 * time.Minute})
	r.seed(jobRow{lease: "elsewhere", result: "failed", ran: time.Second, age: 2 * time.Minute, branch: "feature"})
	r.seed(jobRow{lease: "two", result: "failed", ran: time.Second, age: time.Minute})
	r.now = r.now.Add(5 * time.Minute)
	r.pass()

	if got := r.record.readCount(); got != 1 {
		t.Errorf("read GitHub %d times for one run", got)
	}
	if len(r.record.asked) != 1 || r.record.asked[0] != "run acme/api 31" {
		t.Errorf("asked %v, want the job's own run", r.record.asked)
	}
	// THE JOB ON ANOTHER BRANCH BETWEEN THEM BROKE NOTHING.
	if got := r.owedLeases(); len(got) != 1 || got[0] != "two:failed" {
		t.Errorf("owed = %v, want the second on main in a row", got)
	}
}

// A STEP THE RULE NAMES HAS TO BE THE ONE THAT FAILED, read from one read of the run,
// for the job's own runner. Only a hit asks, and a job GitHub has not concluded waits:
// a step still running has no conclusion yet.
func TestAStepNarrowsAHitAndOnlyAConcludedJobDecides(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.Match.Step = "Deploy*" }))

	r.seed(jobRow{lease: "fine", result: "succeeded", ran: time.Second, age: time.Second})
	r.pass()
	if got := r.record.readCount(); got != 0 {
		t.Errorf("a job that succeeded read its steps %d times", got)
	}

	r.record.steps = map[string][]JobStep{
		provider.InstanceName("build"):  {{Name: "Build", Conclusion: "failure"}},
		provider.InstanceName("deploy"): {{Name: "Deploy to eu", Conclusion: ""}},
		"billet-another-lease":          {{Name: "Deploy to eu", Conclusion: "failure"}},
	}
	r.record.unfinished = true
	r.seed(jobRow{lease: "build", result: "failed", ran: time.Second, age: time.Second, name: "other", run: 41})
	r.seed(jobRow{lease: "deploy", result: "failed", ran: time.Second, age: time.Second, name: "third", run: 42})
	r.pass()
	if got := r.owedLeases(); len(got) != 0 || r.marked() != 1 {
		t.Fatalf("owed %v, %d marks, want nothing decided while GitHub has not concluded the jobs", got, r.marked())
	}

	// CONCLUDED: the job that failed in another step is a miss, and the one that
	// failed in the step the rule names fires.
	r.record.unfinished = false
	r.record.steps[provider.InstanceName("deploy")] = []JobStep{{Name: "Deploy to eu", Conclusion: "failure"}}
	r.now = r.now.Add(time.Minute)
	r.pass()
	if got := r.owedLeases(); len(got) != 1 || got[0] != "deploy:failed" {
		t.Errorf("owed = %v, want the failure in the step the rule names", got)
	}
	for _, want := range []string{"jobs acme/api 41", "jobs acme/api 42"} {
		found := false
		for _, asked := range r.record.asked {
			found = found || asked == want
		}
		if !found {
			t.Errorf("never asked %q; asked %v", want, r.record.asked)
		}
	}
}

// COULD NOT TELL WAITS, AND THEN SAYS SO. A read that fails is not a miss and not a
// hit: the job is asked about again, and an hour after GitHub was first asked it is
// judged unknown, which moves no streak and sends nothing.
func TestAReadThatFailsWaitsThenIsJudgedUnknownAndBreaksNoStreak(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) {
		c.Match.Branch = "main"
		c.InARow = 2
		c.Cooldown = "0s"
	}))

	r.seed(jobRow{lease: "before", result: "failed", ran: time.Second, age: time.Second, branch: "main"})
	r.now = r.now.Add(5 * time.Minute)
	r.pass()

	r.record.err = errors.New("HTTP 403: Resource not accessible by integration")
	r.seed(jobRow{lease: "unread", result: "failed", ran: time.Second, age: time.Second})
	r.now = r.now.Add(5 * time.Minute)
	r.pass()
	reads := r.record.readCount()
	if reads == 0 {
		t.Fatal("GitHub was not asked")
	}
	if got := r.marked(); got != 1 {
		t.Fatalf("a read that failed was recorded: %d marks", got)
	}

	r.pass()
	if got := r.record.readCount(); got <= reads {
		t.Errorf("the job was not asked about again: %d reads", got)
	}

	r.now = r.now.Add(alertReadWindow + time.Minute)
	r.pass()
	if got := r.marked(); got != 2 {
		t.Fatalf("past the window, %d marks, want the unknown recorded", got)
	}
	if got := r.outcome("unread", "failed"); got != "unknown" {
		t.Errorf("unread was judged %q, want unknown, which moves no streak", got)
	}
	if due := r.owed(); len(due) != 0 {
		t.Errorf("an unknown job is owed: %+v", due)
	}

	// UNKNOWN IS NOT A MISS: the next failure on main is the second in a row.
	r.record.err = nil
	r.seed(jobRow{lease: "after", result: "failed", ran: time.Second, age: time.Second, branch: "main"})
	r.now = r.now.Add(5 * time.Minute)
	r.pass()
	if got := r.owedLeases(); len(got) != 1 || got[0] != "after:failed" {
		t.Errorf("owed = %v, want the unknown to have broken nothing", got)
	}
}

// A PASS WITH NO READ LEFT ASKED NOTHING, AND COSTS A JOB NO TIME: its window starts
// with the first request actually made for it, however long it waited for one.
func TestTheReadWindowStartsWithTheFirstRequest(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.Match.Branch = "main" }))
	r.record.branch = "main"
	r.record.remaining, r.record.limit = 100, 5000

	r.seed(jobRow{lease: "waiting", result: "failed", ran: time.Second, age: time.Second})
	r.now = r.now.Add(5 * time.Minute)
	r.pass()

	// WELL PAST THE WINDOW, STILL WITH NO READ LEFT: nothing is decided.
	r.now = r.now.Add(3 * alertReadWindow)
	r.pass()
	if got := r.marked(); got != 0 || r.record.readCount() != 0 {
		t.Fatalf("%d marks and %d reads with no read left, want neither", got, r.record.readCount())
	}

	// THE BUDGET COMES BACK: the job is read and judged, not written off.
	r.record.remaining = 5000
	r.pass()
	if got := r.owedLeases(); len(got) != 1 || got[0] != "waiting:failed" {
		t.Errorf("owed = %v, want the job judged on its read", got)
	}
}

// THE RESERVE IS LEFT, AND EACH INSTALLATION HAS ITS SHARE OF A PASS, because this
// decides nothing about a runner; one read of a run serves every job of it.
func TestAlertReadsLeaveTheReserveAndTakeTheirShare(t *testing.T) {
	t.Parallel()

	stepRule := atRule(func(c *config.AlertRule) { c.Match.Step = "Deploy*" })

	r := started(t, stepRule)
	r.record.remaining, r.record.limit = 100, 5000
	r.seed(jobRow{lease: "held", result: "failed", ran: time.Second, age: time.Second})
	r.pass()
	if got := r.record.readCount(); got != 0 {
		t.Errorf("read %d times on an installation down to its reserve", got)
	}

	r = started(t, stepRule)
	for i := range alertRunsPerInstallation + 2 {
		r.seed(jobRow{lease: fmt.Sprintf("job-%d", i), result: "failed", ran: time.Second, age: time.Second,
			name: fmt.Sprintf("job-%d", i), run: int64(100 + i)})
	}
	r.pass()
	if got := r.record.readCount(); got != alertRunsPerInstallation {
		t.Errorf("%d reads in one pass, want the share's %d", got, alertRunsPerInstallation)
	}

	// A READ IS ADMITTED BY WHAT IT CAN COST: a thousand and five left of five thousand
	// leaves a one-page read above the reserve and an eight-page one below it.
	pages := started(t, stepRule)
	pages.record.remaining, pages.record.limit = 1005, 5000
	pages.seed(jobRow{lease: "steps", result: "failed", ran: time.Second, age: time.Second})
	pages.pass()
	if got := pages.record.readCount(); got != 0 {
		t.Errorf("an eight-page read was made %d times into the reserve", got)
	}

	branch := started(t, atRule(func(c *config.AlertRule) { c.Match.Branch = "main" }))
	branch.record.remaining, branch.record.limit, branch.record.branch = 1005, 5000, "main"
	branch.seed(jobRow{lease: "branch", result: "failed", ran: time.Second, age: time.Second})
	branch.pass()
	if got := branch.record.readCount(); got != 1 {
		t.Errorf("a one-page read above the reserve was made %d times, want 1", got)
	}

	same := started(t, stepRule)
	for i := range alertRunsPerInstallation + 2 {
		same.seed(jobRow{lease: fmt.Sprintf("job-%d", i), result: "failed", ran: time.Second, age: time.Second,
			name: fmt.Sprintf("job-%d", i)})
	}
	same.pass()
	if got := same.record.readCount(); got != 1 {
		t.Errorf("%d reads for one run's jobs, want one", got)
	}
}

// A DESTINATION THAT FAILS GETS ITS TRIES, BOUNDED, spaced and reported, and never more.
func TestADeliveryIsBoundedAndSpaced(t *testing.T) {
	t.Parallel()

	var tries atomic.Int32
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tries.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(failing.Close)

	r := newAlertStack(t, atRule())
	dest := alerts.NewSender("hook", alerts.URL(failing.URL+"/secret-path"))
	if _, err := r.a.RecordAlertJudgement(t.Context(), &alloc.AlertJudgement{Rule: "deploys", LeaseID: "job", Condition: "failed",
		Key: "k", Outcome: alloc.AlertHit, InARow: 1, Notices: []alloc.AlertNotice{{Destination: "hook", Payload: []byte("{}")}}}); err != nil {
		t.Fatal(err)
	}

	// EACH PASS TAKES TWO SECONDS, on the test's word rather than the runner's: a try's
	// wait is counted from when it ended, two seconds after the pass's clock, so every
	// instant below is exact however loaded the runner is.
	const pass = 2 * time.Second

	r.s.alertElapsed = func(time.Time) time.Duration { return pass }

	// THE CONTRACT, AS WRITTEN: five tries, the waits between them 30 s doubling, so a
	// change to either is a change this test sees.
	const limit = 5

	waits := []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second, 240 * time.Second}

	for try := int32(1); try <= limit; try++ {
		r.s.deliverAlertsOnce(t.Context(), "hook", dest, r.now)
		if got := tries.Load(); got != try {
			t.Fatalf("after try %d: %d requests", try, got)
		}

		if try == limit {
			break
		}

		// DUE A WAIT AFTER THE TRY ENDED, to the nanosecond: not an instant before it, and
		// at it, the next try.
		wait := waits[try-1]
		due := r.now.Add(pass + wait)

		r.s.deliverAlertsOnce(t.Context(), "hook", dest, due.Add(-time.Nanosecond))
		if got := tries.Load(); got != try {
			t.Fatalf("after try %d a request came a nanosecond inside its wait of %s after the try ended", try, wait)
		}

		r.now = due
	}

	r.s.deliverAlertsOnce(t.Context(), "hook", dest, r.now.Add(24*time.Hour))
	if got := tries.Load(); got != limit {
		t.Errorf("%d requests, want the limit's %d", got, limit)
	}

	report, err := r.a.AlertReport(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Failures) != 1 || !strings.Contains(report.Failures[0].Failure, "503") {
		t.Fatalf("failures = %+v", report.Failures)
	}
	if strings.Contains(report.Failures[0].Failure, "secret-path") {
		t.Errorf("the ledger holds the address: %+v", report.Failures[0])
	}
}

// A TRY'S WAIT IS COUNTED FROM WHEN IT ENDED, not from when the look at the queue
// began: a slow look does not make the next try come early.
func TestARetryWaitsFromWhenItsTryEnded(t *testing.T) {
	t.Parallel()

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(slow.Close)

	r := newAlertStack(t, atRule())
	dest := alerts.NewSender("hook", alerts.URL(slow.URL))
	if _, err := r.a.RecordAlertJudgement(t.Context(), &alloc.AlertJudgement{Rule: "deploys", LeaseID: "job", Condition: "failed",
		Key: "k", Outcome: alloc.AlertHit, InARow: 1, Notices: []alloc.AlertNotice{{Destination: "hook", Payload: []byte("{}")}}}); err != nil {
		t.Fatal(err)
	}

	// THE PASS'S OWN SPAN, measured around it: the try ended within it, so its wait ends
	// no later than a wait after it, however slow the runner.
	began := time.Now()
	r.s.deliverAlertsOnce(t.Context(), "hook", dest, r.now)
	outer := time.Since(began)

	due, err := r.a.DueAlertNotices(t.Context(), "hook", r.now.Add(alertRetryFirst+100*time.Millisecond), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 {
		t.Errorf("due %d notices a wait after the look began, before a wait after the try ended", len(due))
	}

	// AND IT IS DUE AGAIN, a wait after the pass ended at the latest, its one failed try
	// counted: not settled, and not put off past its wait.
	due, err = r.a.DueAlertNotices(t.Context(), "hook", r.now.Add(alertRetryFirst+outer), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].Attempts != 1 {
		t.Errorf("a wait after the pass ended, due %+v, want the notice with its one try", due)
	}
}

// EACH NOTICE IN A PASS WAITS FROM ITS OWN TRY'S END: a second notice sent after the first
// is due a wait after its own send ended, not the first's.
func TestEachRetryInAPassWaitsFromItsOwnTry(t *testing.T) {
	t.Parallel()

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(failing.Close)

	r := newAlertStack(t, atRule())
	dest := alerts.NewSender("hook", alerts.URL(failing.URL))

	for _, lease := range []string{"job-a", "job-b"} {
		if _, err := r.a.RecordAlertJudgement(t.Context(), &alloc.AlertJudgement{Rule: "deploys", LeaseID: lease,
			Condition: "failed", Key: lease, Outcome: alloc.AlertHit, InARow: 1,
			Notices: []alloc.AlertNotice{{Destination: "hook", Payload: []byte("{}")}}}); err != nil {
			t.Fatal(err)
		}
	}

	// THE FIRST SEND ENDS TWO SECONDS INTO THE PASS, THE SECOND FIVE.
	var sends atomic.Int32

	r.s.alertElapsed = func(time.Time) time.Duration {
		if sends.Add(1) == 1 {
			return 2 * time.Second
		}

		return 5 * time.Second
	}

	r.s.deliverAlertsOnce(t.Context(), "hook", dest, r.now)

	dueAt := func(at time.Time) int {
		t.Helper()

		due, err := r.a.DueAlertNotices(t.Context(), "hook", at, 10)
		if err != nil {
			t.Fatal(err)
		}

		return len(due)
	}

	first, second := r.now.Add(2*time.Second+30*time.Second), r.now.Add(5*time.Second+30*time.Second)

	if got := dueAt(first.Add(-time.Nanosecond)); got != 0 {
		t.Errorf("%d notices due before the first's wait ended", got)
	}

	if got := dueAt(first); got != 1 {
		t.Errorf("%d notices due when the first's wait ended, want the first alone", got)
	}

	if got := dueAt(second.Add(-time.Nanosecond)); got != 1 {
		t.Errorf("%d notices due before the second's own wait ended, want the first alone", got)
	}

	if got := dueAt(second); got != 2 {
		t.Errorf("%d notices due when the second's wait ended, want both", got)
	}
}

// AN ANSWER TRYING AGAIN CANNOT HELP ENDS AT ONCE, and is reported.
func TestAPermanentAnswerIsNotTriedAgain(t *testing.T) {
	t.Parallel()

	var tries atomic.Int32
	gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tries.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(gone.Close)

	r := newAlertStack(t, atRule())
	dest := alerts.NewSender("hook", alerts.URL(gone.URL))
	if _, err := r.a.RecordAlertJudgement(t.Context(), &alloc.AlertJudgement{Rule: "deploys", LeaseID: "job", Condition: "failed",
		Key: "k", Outcome: alloc.AlertHit, InARow: 1, Notices: []alloc.AlertNotice{{Destination: "hook", Payload: []byte("{}")}}}); err != nil {
		t.Fatal(err)
	}

	// A DAY APART, so a retry it was wrongly given would have come round.
	for day := 1; day <= 3; day++ {
		r.s.deliverAlertsOnce(t.Context(), "hook", dest, r.now.Add(time.Duration(day)*24*time.Hour))
	}
	if got := tries.Load(); got != 1 {
		t.Errorf("%d requests, want 1", got)
	}

	report, err := r.a.AlertReport(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Failures) != 1 || !strings.Contains(report.Failures[0].Failure, "403") {
		t.Errorf("failures = %+v, want the 403 given up on", report.Failures)
	}
}

// A DESTINATION THAT HANGS HOLDS UP ONLY ITSELF. Two real queues side by side: the one
// whose request is demonstrably inside its hang does not stop the other delivering.
func TestADestinationThatHangsHoldsUpOnlyItsOwnQueue(t *testing.T) {
	t.Parallel()

	// RELEASED BEFORE THE SERVER CLOSES, which waits for its handlers: cleanups run
	// last first, so this one is registered after the server's.
	release := make(chan struct{})
	entered := make(chan struct{}, 8)
	hung := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(hung.Close)
	t.Cleanup(func() { close(release) })

	r := newAlertStack(t, atRule())
	if _, err := r.a.RecordAlertJudgement(t.Context(), &alloc.AlertJudgement{Rule: "deploys", LeaseID: "job", Condition: "failed",
		Key: "k", Outcome: alloc.AlertHit, InARow: 1, Notices: []alloc.AlertNotice{
			{Destination: "stuck", Payload: []byte("{}")}, {Destination: "hook", Payload: []byte(`{"to":"hook"}`)},
		}}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// WHAT THE STOP IS TAKEN FOR is in the log: a failed try would be recorded there.
	logged := &lockedBuffer{}
	r.s.log = slog.New(slog.NewTextHandler(logged, nil))

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.s.deliverAlertsOnce(ctx, "stuck", alerts.NewSender("stuck", alerts.URL(hung.URL)), r.now)
	}()

	<-entered

	r.deliver()
	select {
	case body := <-r.bodies:
		if body != `{"to":"hook"}` {
			t.Errorf("the other destination got %q", body)
		}
	default:
		t.Error("the other destination got nothing while one hung")
	}

	// AND A STOP ENDS THE HUNG REQUEST AT ONCE, well inside the sender's own bound,
	// with its try uncounted: it was not an answer.
	stopped := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a stop did not end a hung delivery")
	}
	if strings.Contains(logged.String(), "failed try") || strings.Contains(logged.String(), "gave up") {
		t.Errorf("a stop was taken for a failed try:\n%s", logged.String())
	}
	if took := time.Since(stopped); took > 3*time.Second {
		t.Errorf("a stop took %s to end a hung delivery", took)
	}

	due, err := r.a.DueAlertNotices(t.Context(), "stuck", r.now.Add(time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].Attempts != 0 {
		t.Errorf("after a stop = %+v, want it still owed with no try counted", due)
	}
}

// WHAT IS OWED TO A DESTINATION THE CONFIG NO LONGER NAMES IS GIVEN UP ON, with why,
// and what is owed to one it does name is left to its loop.
func TestNoticesOwedToARemovedDestinationAreGivenUpOn(t *testing.T) {
	t.Parallel()

	r := newAlertStack(t, atRule())
	if _, err := r.a.RecordAlertJudgement(t.Context(), &alloc.AlertJudgement{Rule: "deploys", LeaseID: "job", Condition: "failed",
		Key: "k", Outcome: alloc.AlertHit, InARow: 1, Notices: []alloc.AlertNotice{
			{Destination: "removed", Payload: []byte("{}")}, {Destination: "hook", Payload: []byte("{}")},
		}}); err != nil {
		t.Fatal(err)
	}

	r.s.settleRemovedDestinations(t.Context())

	report, err := r.a.AlertReport(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Failures) != 1 || report.Failures[0].Destination != "removed" ||
		!strings.Contains(report.Failures[0].Failure, "no longer in server.alerts") {
		t.Errorf("failures = %+v", report.Failures)
	}
	if due := r.owed(); len(due) != 1 {
		t.Errorf("the configured destination is owed %d, want its one", len(due))
	}
}

// THE PASS'S MEMORY OF WHAT IT JUDGED IS THE LEDGER'S, read again at each prune, so it
// does not grow with the process's life: a judgement the ledger has let go is let go
// here too.
func TestTheJudgedSetIsReadAgainAtEachPrune(t *testing.T) {
	t.Parallel()

	r := started(t, atRule(func(c *config.AlertRule) { c.Cooldown = "0s" }))
	r.seed(jobRow{lease: "one", result: "failed", ran: time.Second, age: time.Second})
	r.now = r.now.Add(5 * time.Minute)
	r.pass()
	if len(r.sweep.judged) != 1 {
		t.Fatalf("judged = %v", r.sweep.judged)
	}

	r.sweep.judged[alloc.AlertMark{Rule: "deploys", LeaseID: "long-gone", Condition: "failed"}] = true
	r.now = r.now.Add(alertPruneEvery + time.Minute)
	r.pass()

	if _, kept := r.sweep.judged[alloc.AlertMark{Rule: "deploys", LeaseID: "long-gone", Condition: "failed"}]; kept {
		t.Error("a judgement the ledger does not hold was kept")
	}
	if !r.sweep.judged[alloc.AlertMark{Rule: "deploys", LeaseID: "one", Condition: "failed"}] {
		t.Error("a judgement the ledger holds was forgotten")
	}
}

// THE OPTION CARRIES WHAT THERE IS: nothing for an empty set, and destinations with no
// rule, which still deliver what they are owed.
func TestAlertsCarryRulesOrDestinations(t *testing.T) {
	t.Parallel()

	if s := New(nil, nil, nil, "owner", nil, WithAlerts(&Alerts{})); s.alerts != nil {
		t.Error("an empty set was kept")
	}
	if s := New(nil, nil, nil, "owner", nil, WithAlerts(nil)); s.alerts != nil {
		t.Error("nil was kept")
	}

	only := &Alerts{Destinations: map[string]AlertDestination{"hook": {Sender: alerts.NewSender("hook", "https://x")}}}
	if s := New(nil, nil, nil, "owner", nil, WithAlerts(only)); s.alerts != only {
		t.Error("destinations with no rule were dropped, and what they are owed with them")
	}
}

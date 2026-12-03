package schedulectl

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

const (
	host        = "fc-1"
	store       = "ceph:fsid/pool"
	image       = "ubuntu-2404-x64@verified"
	holder      = "incarnation-one"
	deployment  = "deployment-under-test"
	fingerprint = "sha256:fingerprint"
	repository  = "acme/test"
	repoID      = 7777
	ownerID     = 583231
	orgID       = 9919
)

// access is GitHub's word on the owner, which a test sets: nil proves them.
type access struct {
	workspacectl.WriteAccess

	mu  sync.Mutex
	err error
}

func (a *access) set(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.err = err
}

func (a *access) ResolveRepository(context.Context, string) (int64, error) { return repoID, nil }

func (a *access) ProveNewOwner(context.Context, string, string, string) (alloc.ProvedOwner, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	return alloc.ProvedOwner{User: ownerID, Organisation: orgID, Repository: repoID}, a.err
}

// agents is the guest's word on its agent, which a test sets.
type agents struct {
	mu    sync.Mutex
	agent Agent
	reads atomic.Int32
}

func (a *agents) set(agent Agent) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.agent = agent
}

func (a *agents) AgentState(context.Context, workspace.Workspace) Agent {
	a.reads.Add(1)
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.agent
}

type branches struct{}

func (branches) Branch(context.Context, workspace.Workspace) (string, bool) {
	return "billet/fix-flaky", true
}

type pulls struct{}

func (pulls) Find(context.Context, string, int64, string) PullRequest {
	return PullRequest{Pushed: schedule.Pushed, Number: 42, URL: "https://github.com/acme/test/pull/42"}
}

// clock is the controller's and the ledger's time, moved by a test.
type clock struct{ at atomic.Pointer[time.Time] }

func (c *clock) set(t time.Time) { c.at.Store(&t) }
func (c *clock) now() time.Time  { return *c.at.Load() }

// harness is a ledger with one host and a published golden of acme/test, the owner proved
// signed in from a workspace, a schedule of theirs every day at 09:00 UTC, and a controller.
type harness struct {
	a      *alloc.Allocator
	epoch  int64
	clock  *clock
	access *access
	agents *agents
	req    *workspacectl.Requests
	c      *Controller
	s      schedule.Schedule
}

func newHarness(t *testing.T, end schedule.EndPolicy, keepHours int) *harness {
	t.Helper()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	clk := &clock{}
	clk.set(time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC))

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB}, nil, alloc.WithClock(clk.now))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	epoch, err := a.RegisterNode(ctx, alloc.NodeRegistration{
		Name: host, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
		WireMax: nodeapi.Version, WireVersion: nodeapi.Version, RunsWorkspaces: true, BuildsGoldens: true,
		GoldenStore: store,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	cfg := &config.WorkspacesConfig{GoldenImages: []string{image}, MaxVCPU: 4, MaxMemory: 8 * config.GiB,
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}

	acc := &access{}

	req, err := workspacectl.NewRequests(a, cfg, workspacectl.WithWriteAccess(acc))
	if err != nil {
		t.Fatalf("NewRequests: %v", err)
	}

	h := &harness{a: a, epoch: epoch, clock: clk, access: acc, agents: &agents{}, req: req}
	h.publish(t)
	h.signIn(t)

	s, err := a.CreateSchedule(ctx, alloc.ScheduleRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: ownerID, OrganisationID: orgID, Repository: repository,
		RepositoryID: repoID, Name: "nightly", Prompt: "Fix the flaky test.", Agent: schedule.AgentClaudeCode,
		PermissionMode: schedule.PermissionAcceptEdits, TimeLimit: time.Hour, End: end, KeepHours: keepHours,
		Rule:     schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays, At: 9 * 60},
		Timezone: "UTC", CreatedBy: "octocat",
	}, schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	h.s = s

	h.c, err = New(Deps{Alloc: a, Proofs: req, Removals: req, Agents: h.agents, Branches: branches{},
		PullRequests: pulls{}, Homes: true, Settings: config.ScheduleSettings{Timezone: "UTC", MaxPerOwner: 10,
			ConcurrentRuns: 2, RunsPerDay: 24, Grace: 15 * time.Minute}}, WithClock(clk.now))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return h
}

// publish builds and publishes a golden of acme/test with its host's fingerprint.
func (h *harness) publish(t *testing.T) {
	t.Helper()

	ctx := t.Context()

	g, err := h.req.BuildGolden(ctx, alloc.GoldenBuildRequest{Scope: repository, Image: image, VCPU: 2,
		Memory: 4 * config.GiB, RequestedBy: "test"})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	b, err := h.a.WorkspaceCompute(ctx, g.BuilderCompute)
	if err != nil {
		t.Fatalf("WorkspaceCompute: %v", err)
	}

	next, err := h.a.MarkComputeLaunching(ctx, b.ID, b.Epoch, holder)
	if err == nil {
		next, err = h.a.MarkComputeRunning(ctx, b.ID, next)
	}

	if err == nil {
		err = h.a.RecordGoldenEvidence(ctx, b.ID, next, holder, deployment, workspace.GoldenEvidence{
			Deployment: deployment, Builder: b.ID, Scope: g.Scope, Disk: "golden@g1", Fingerprint: fingerprint,
			Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
		})
	}

	if err == nil {
		err = h.a.MarkComputeGone(ctx, b.ID, next, workspace.ProofTeardownStopped, "")
	}

	if err == nil {
		err = h.a.PublishGolden(ctx, g.ID)
	}

	if err == nil {
		err = h.a.RecordNodeFingerprint(ctx, host, h.epoch, image, fingerprint)
	}

	if err != nil {
		t.Fatalf("publish the golden: %v", err)
	}
}

// signIn is a workspace of the owner's that proved their home mounted.
func (h *harness) signIn(t *testing.T) {
	t.Helper()

	ws, err := h.req.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: repository, Name: "signed-in", By: "test"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if err := h.a.SetConversationHome(t.Context(), ws.ID, "cephfs"); err != nil {
		t.Fatalf("SetConversationHome: %v", err)
	}
}

// pass runs one pass, failing the test on its error.
func (h *harness) pass(t *testing.T) {
	t.Helper()

	if err := h.c.Pass(t.Context()); err != nil {
		t.Fatalf("Pass: %v", err)
	}
}

// only is the schedule's one run.
func (h *harness) only(t *testing.T) schedule.Run {
	t.Helper()

	runs, err := h.a.ScheduleRuns(t.Context(), h.s.ID, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("the schedule's runs are %+v (%v), want one", runs, err)
	}

	return runs[0]
}

// running moves the run's workspace's compute to running, as its node's start would.
func (h *harness) running(t *testing.T, run schedule.Run) workspace.Workspace {
	t.Helper()

	ctx := t.Context()

	ws, err := h.a.Workspace(ctx, run.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}

	cmp, err := h.a.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		t.Fatal(err)
	}

	next, err := h.a.MarkComputeLaunching(ctx, cmp.ID, cmp.Epoch, holder)
	if err == nil {
		_, err = h.a.MarkComputeRunning(ctx, cmp.ID, next)
	}

	if err == nil {
		err = h.a.FinishStart(ctx, ws.ID, ws.Epoch, cmp.ID)
	}

	if err != nil {
		t.Fatalf("start the run's workspace: %v", err)
	}

	ws, err = h.a.Workspace(ctx, run.WorkspaceID)
	if err != nil || ws.State != workspace.StateRunning {
		t.Fatalf("the run's workspace is %s (%v), want running", ws.State, err)
	}

	return ws
}

// A RUN GOES FROM ITS SLOT TO ITS END: fired at its slot, its workspace created with its
// task, running once its workspace is, ended on its guest's finished, its branch and pull
// request recorded, and its workspace's guarded removal asked by its schedule.
func TestARunGoesFromItsSlotToItsEnd(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	ctx := t.Context()

	h.pass(t)

	if runs, err := h.a.ScheduleRuns(ctx, h.s.ID, 10); err != nil || len(runs) != 0 {
		t.Fatalf("a schedule not yet due fired %d runs (%v)", len(runs), err)
	}

	h.clock.set(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))
	h.pass(t)

	run := h.only(t)
	if run.State != schedule.RunStarting || run.WorkspaceName != "nightly-20261203-0900" {
		t.Fatalf("after its slot's pass the run is %+v, want starting its workspace", run)
	}

	if prompt, mode, found, err := h.a.WorkspaceTask(ctx, run.WorkspaceID); err != nil || !found ||
		prompt != h.s.Prompt ||
		mode != schedule.PermissionAcceptEdits {
		t.Fatalf("the workspace's task is %q/%s (%t), want the schedule's", prompt, mode, found)
	}

	ws := h.running(t, run)

	h.clock.set(time.Date(2026, 12, 3, 9, 2, 0, 0, time.UTC))
	h.pass(t)

	if run = h.only(t); run.State != schedule.RunRunning || run.StartedAt.IsZero() {
		t.Fatalf("once its workspace runs, the run is %+v, want running", run)
	}

	h.agents.set(Agent{Read: true, State: "finished", Event: "Stop", At: time.Date(2026, 12, 3, 9, 20, 0, 0, time.UTC)})
	h.clock.set(time.Date(2026, 12, 3, 9, 21, 0, 0, time.UTC))
	h.pass(t)
	h.pass(t)

	run = h.only(t)
	if run.State != schedule.RunEnded || run.Outcome != schedule.OutcomeFinished || run.Branch != "billet/fix-flaky" ||
		run.PRNumber != 42 || run.BranchPushed != schedule.Pushed || run.Removal != schedule.RemovalRequested {
		t.Fatalf("after its agent finished the run is %+v, want ended finished with its PR and its removal asked", run)
	}

	after, err := h.a.Workspace(ctx, ws.ID)
	if err != nil || !after.GuardedRemoval() || after.RequestedBy != "schedule:"+h.s.ID {
		t.Errorf("the run's workspace asks %s guarded %t by %q (%v), want its schedule's guarded removal",
			after.Request, after.RequestGuarded, after.RequestedBy, err)
	}
}

// COULD-NOT-TELL HOLDS A RUN FIRING UNTIL ITS GRACE HAS PASSED, then fails it, never started
// late; GitHub's refusal refuses it at once.
func TestCouldNotTellHoldsARunUntilItsGrace(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		err    error
		after  time.Duration
		state  schedule.RunState
		reason schedule.Reason
	}{
		"could not tell, within the grace": {errors.New("github: timeout"), 5 * time.Minute, schedule.RunFiring, ""},
		"could not tell, past the grace": {errors.New("github: timeout"), 20 * time.Minute, schedule.RunEnded,
			schedule.ReasonStartWindowPassed},
		"GitHub refused": {github.ErrNoWriteAccess, time.Minute, schedule.RunEnded, schedule.ReasonNoWriteAccess},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, schedule.EndDestroy, 0)
			h.access.set(c.err)

			slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
			h.clock.set(slot)
			h.pass(t)

			// COULD-NOT-TELL HOLDS IT FIRING; a refusal has ended it already.
			if run := h.only(t); c.reason != schedule.ReasonNoWriteAccess && run.State != schedule.RunFiring {
				t.Fatalf("an unproved run is %+v, want held firing", run)
			}

			h.clock.set(slot.Add(c.after))
			h.pass(t)

			run := h.only(t)
			if run.State != c.state || run.Reason != c.reason || run.WorkspaceID != "" {
				t.Errorf("the run is %s/%s with workspace %q, want %s/%s and none made", run.State, run.Reason,
					run.WorkspaceID, c.state, c.reason)
			}
		})
	}
}

// A RUN ENDS ONLY ON ITS OWN AGENT'S FINISHED, STAMPED AFTER IT BEGAN: one from before ends
// nothing; an agent never seen taking its prompt fails it after its window; its time limit
// times it out.
func TestARunEndsOnlyOnWhatItsOwnAgentDid(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		agent   Agent
		at      time.Duration
		outcome schedule.Outcome
		reason  schedule.Reason
	}{
		"a finished from before the run": {Agent{Read: true, State: "finished", At: time.Date(2026, 12, 3, 8, 0, 0, 0,
			time.UTC)}, 5 * time.Minute, "", ""},
		"an agent never seen": {Agent{Read: true, State: "none"}, 11 * time.Minute, schedule.OutcomeFailed,
			schedule.ReasonAgentNotStarted},
		"an unread agent": {Agent{}, 5 * time.Minute, "", ""},
		"working past its limit": {Agent{Read: true, State: "working", At: time.Date(2026, 12, 3, 9, 3, 0, 0, time.UTC)},
			61 * time.Minute, schedule.OutcomeTimedOut, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, schedule.EndKeep, 0)

			slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
			h.clock.set(slot)
			h.pass(t)
			h.running(t, h.only(t))

			h.clock.set(slot.Add(time.Minute))
			h.pass(t)

			h.agents.set(c.agent)
			h.clock.set(slot.Add(time.Minute + c.at))
			h.pass(t)
			h.pass(t)

			run := h.only(t)
			if run.Outcome != c.outcome || run.Reason != c.reason {
				t.Errorf("the run ended %q/%q (%s), want %q/%q", run.Outcome, run.Reason, run.State, c.outcome,
					c.reason)
			}

			if c.outcome != "" && (run.State != schedule.RunEnded || run.Removal != "") {
				t.Errorf("a kept run is %s with removal %q, want ended and nothing asked", run.State, run.Removal)
			}
		})
	}
}

// A KEPT WORKSPACE'S REMOVAL IS ASKED ONCE ITS HOURS HAVE PASSED, guarded, by its schedule.
func TestAKeptWorkspacesRemovalIsAskedOnceItsHoursHavePassed(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndKeepHours, 2)

	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	h.clock.set(slot)
	h.pass(t)
	h.running(t, h.only(t))

	h.clock.set(slot.Add(time.Minute))
	h.pass(t)

	h.agents.set(Agent{Read: true, State: "finished", At: slot.Add(10 * time.Minute)})
	h.clock.set(slot.Add(11 * time.Minute))
	h.pass(t)
	h.pass(t)

	run := h.only(t)
	if run.State != schedule.RunEnded || !run.RemoveAfter.Equal(slot.Add(11*time.Minute).Add(2*time.Hour)) ||
		run.Removal != "" {
		t.Fatalf("a kept run is %+v, want ended, its removal due two hours on and not yet asked", run)
	}

	h.clock.set(run.RemoveAfter.Add(time.Minute))
	h.pass(t)

	if run = h.only(t); run.Removal != schedule.RemovalRequested {
		t.Errorf("past its hours the kept workspace's removal is %q, want asked", run.Removal)
	}
}

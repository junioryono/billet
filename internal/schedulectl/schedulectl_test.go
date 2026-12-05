package schedulectl

import (
	"context"
	"errors"
	"strings"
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
	// proved, when set, is who GitHub now says the names are: a login or a repository
	// renamed and its name given to another.
	proved *alloc.ProvedOwner
}

func (a *access) set(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.err = err
}

func (a *access) ResolveRepository(context.Context, string) (int64, error) { return repoID, nil }

// ReadGoldenFile finds no declaration: a golden of its image alone.
func (a *access) ReadGoldenFile(context.Context, string, string) (github.GoldenFile, error) {
	return github.GoldenFile{RepositoryID: repoID, Repository: repository, Commit: strings.Repeat("a", 40)}, nil
}

func (a *access) ProveNewOwner(context.Context, string, string, string) (alloc.ProvedOwner, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.proved != nil {
		return *a.proved, a.err
	}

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

	return newHarnessSealed(t, end, keepHours, true)
}

// newHarnessSealed is newHarness, its ledger holding a sealing key only when sealed: a
// deployment with none refuses every suspend (#514).
func newHarnessSealed(t *testing.T, end schedule.EndPolicy, keepHours int, sealed bool) *harness {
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

	// A DEPLOYMENT THAT SUSPENDS HAS A SEALING KEY (#514): the ledger's record of one is all a
	// suspend's request asks, and this harness seals nothing.
	if sealed {
		if err := a.RegisterSealingKey(ctx, strings.Repeat("1", 32), strings.Repeat("a", 64), "test"); err != nil {
			t.Fatalf("RegisterSealingKey: %v", err)
		}
	}

	epoch, err := a.RegisterNode(ctx, alloc.NodeRegistration{
		Name: host, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
		WireMax: nodeapi.Version, WireVersion: nodeapi.Version, RunsWorkspaces: true, BuildsGoldens: true,
		SuspendsWorkspaces: true,
		GoldenStore:        store,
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
		Memory: 4 * config.GiB, RequestedBy: "test"}, workspacectl.DeclarationRead{})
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
		proved *alloc.ProvedOwner
		after  time.Duration
		state  schedule.RunState
		reason schedule.Reason
	}{
		"could not tell, within the grace": {errors.New("github: timeout"), nil, 5 * time.Minute, schedule.RunFiring,
			""},
		"could not tell, past the grace": {errors.New("github: timeout"), nil, 20 * time.Minute, schedule.RunEnded,
			schedule.ReasonStartWindowPassed},
		"GitHub refused": {github.ErrNoWriteAccess, nil, time.Minute, schedule.RunEnded,
			schedule.ReasonNoWriteAccess},
		"the owner's login now another's": {nil, &alloc.ProvedOwner{User: 1, Organisation: orgID,
			Repository: repoID}, time.Minute, schedule.RunEnded, schedule.ReasonNoWriteAccess},
		"the repository's name now another's": {nil, &alloc.ProvedOwner{User: ownerID, Organisation: orgID,
			Repository: 1}, time.Minute, schedule.RunEnded, schedule.ReasonNoWriteAccess},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, schedule.EndDestroy, 0)
			h.access.set(c.err)
			h.access.mu.Lock()
			h.access.proved = c.proved
			h.access.mu.Unlock()

			slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
			h.clock.set(slot)
			h.pass(t)

			// COULD-NOT-TELL HOLDS IT FIRING; a refusal has ended it already.
			if run := h.only(t); c.state == schedule.RunFiring && run.State != schedule.RunFiring {
				t.Fatalf("an unproved run is %+v, want held firing", run)
			}

			h.clock.set(slot.Add(c.after))
			h.pass(t)

			run := h.only(t)
			if run.State != c.state || run.Reason != c.reason || run.WorkspaceID != "" ||
				run.Admitted != (c.state != schedule.RunEnded) {
				t.Errorf("the run is %s/%s with workspace %q, admitted %t, want %s/%s, none made, counted only "+
					"while it may start", run.State, run.Reason, run.WorkspaceID, run.Admitted, c.state, c.reason)
			}
		})
	}
}

// A RUN ENDS ON ITS OWN AGENT'S FINISHED, whenever its guest stamped it: the workspace was
// made for this run, so its guest's record is the run's, and no time of the guest's is
// ordered against the plane's. An unread agent decides nothing; an agent never seen doing
// anything fails the run after its window; one seen working is never failed for it; its time
// limit times it out, and a workspace its policy keeps is suspended, which stops its agent.
func TestARunEndsOnlyOnWhatItsOwnAgentDid(t *testing.T) {
	t.Parallel()

	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	for name, c := range map[string]struct {
		agent   Agent
		at      time.Duration
		outcome schedule.Outcome
		reason  schedule.Reason
	}{
		"a finished its guest stamped before the plane saw it running": {Agent{Read: true, State: "finished",
			At: slot.Add(30 * time.Second)}, 2 * time.Minute, schedule.OutcomeFinished, ""},
		"an unread finished":                             {Agent{State: "finished", At: slot.Add(3 * time.Minute)}, 5 * time.Minute, "", ""},
		"an agent nothing answered for, past its window": {Agent{}, 15 * time.Minute, "", ""},
		"an agent whose record its guest could not read, past its window": {Agent{Read: true, State: "unknown"},
			15 * time.Minute, "", ""},
		"an agent never seen": {Agent{Read: true, State: "none"}, 11 * time.Minute, schedule.OutcomeFailed,
			schedule.ReasonAgentNotStarted},
		"working, stamped before the plane saw it running, past the agent's window": {Agent{Read: true,
			State: "working", At: slot.Add(30 * time.Second)}, 15 * time.Minute, "", ""},
		"working past its limit": {Agent{Read: true, State: "working", At: slot.Add(3 * time.Minute)},
			61 * time.Minute, schedule.OutcomeTimedOut, ""},
		// #1391: AN AGENT ITS GUEST'S SUPERVISOR IS STARTING AGAIN is held, its new attempt's none
		// never read as an agent that did not start; ONE THAT EXITED FOR GOOD ends the run, failed
		// unless it recorded finished, its own /exit too.
		"restarting past its window": {Agent{Read: true, Session: "restarting", State: "none"}, 15 * time.Minute,
			"", ""},
		// THE ENDED AGENT HAD FINISHED THE RUN before it ended: done, as any finished.
		"restarting, finished": {Agent{Read: true, Session: "restarting", State: "finished",
			At: slot.Add(30 * time.Second)}, 2 * time.Minute, schedule.OutcomeFinished, ""},
		"exited, never seen": {Agent{Read: true, Session: "exited", State: "none"}, 2 * time.Minute,
			schedule.OutcomeFailed, schedule.ReasonAgentExited},
		"exited working": {Agent{Read: true, Session: "exited", State: "working", At: slot.Add(30 * time.Second)},
			2 * time.Minute, schedule.OutcomeFailed, schedule.ReasonAgentExited},
		"exited finished": {Agent{Read: true, Session: "exited", State: "finished", At: slot.Add(30 * time.Second)},
			2 * time.Minute, schedule.OutcomeFinished, ""},
		"an unread exit": {Agent{Session: "exited", State: "none"}, 2 * time.Minute, "", ""},
		"exited, its record unread": {Agent{Read: true, Session: "exited", State: "unknown"}, 15 * time.Minute,
			"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, schedule.EndKeep, 0)

			h.clock.set(slot)
			h.pass(t)
			ws := h.running(t, h.only(t))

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

			after, err := h.a.Workspace(t.Context(), ws.ID)
			if err != nil {
				t.Fatal(err)
			}

			// BILLET ENDED IT BEFORE ITS AGENT FINISHED, by its time limit or its agent never
			// starting: the workspace its policy keeps is suspended, which stops its agent.
			suspended := after.Request == workspace.RequestSuspend && after.RequestedBy == "schedule:"+h.s.ID
			if stops := c.outcome == schedule.OutcomeTimedOut || c.outcome == schedule.OutcomeFailed; suspended != stops ||
				(run.Suspension == schedule.SuspensionRequested) != stops {
				t.Errorf("the kept workspace asks %q by %q, the run's suspend %q; want its suspend asked and "+
					"recorded only when billet ended the run before its agent finished", after.Request,
					after.RequestedBy, run.Suspension)
			}
		})
	}
}

// AN AGENT SEEN RESTARTING IS NEVER FAILED AS ONE THAT DID NOT START (#1391): the empty record of
// the attempt its supervisor started again says nothing of whether it began the run, past the
// start window too.
func TestARestartedAgentIsNeverFailedAsNotStarted(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndKeep, 0)
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	h.clock.set(slot)
	h.pass(t)
	h.running(t, h.only(t))

	h.clock.set(slot.Add(time.Minute))
	h.pass(t)

	h.agents.set(Agent{Read: true, Session: "restarting", State: "none"})
	h.clock.set(slot.Add(2 * time.Minute))
	h.pass(t)

	h.agents.set(Agent{Read: true, Session: "up", State: "none"})
	h.clock.set(slot.Add(13 * time.Minute))
	h.pass(t)
	h.pass(t)

	if run := h.only(t); run.State != schedule.RunRunning || run.Outcome != "" {
		t.Errorf("a run whose agent was seen restarting is %s/%s once its new attempt read none past the window, "+
			"want running", run.State, run.Outcome)
	}

	// A RESTART THE CONTROLLER NEVER SAW WAITING, said by the count beside the new attempt.
	g := newHarness(t, schedule.EndKeep, 0)

	g.clock.set(slot)
	g.pass(t)
	g.running(t, g.only(t))

	g.clock.set(slot.Add(time.Minute))
	g.pass(t)

	g.agents.set(Agent{Read: true, Session: "up", State: "none", Restarts: 1})
	g.clock.set(slot.Add(13 * time.Minute))
	g.pass(t)
	g.pass(t)

	if run := g.only(t); run.State != schedule.RunRunning || run.Outcome != "" {
		t.Errorf("a run whose agent was started again between reads is %s/%s past the window, want running",
			run.State, run.Outcome)
	}
}

// A LATER READ THAT RECORDED NOTHING NEVER CLEARS WHAT WAS SEEN: an agent seen working is not
// failed as never started because its guest later answered none.
func TestALaterEmptyReadNeverClearsAnAgentSeenWorking(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndKeep, 0)
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	h.clock.set(slot)
	h.pass(t)
	h.running(t, h.only(t))

	h.clock.set(slot.Add(time.Minute))
	h.pass(t)

	h.agents.set(Agent{Read: true, State: "working", Event: "UserPromptSubmit", At: slot.Add(2 * time.Minute)})
	h.clock.set(slot.Add(2 * time.Minute))
	h.pass(t)

	h.agents.set(Agent{Read: true, State: "none"})
	h.clock.set(slot.Add(13 * time.Minute))
	h.pass(t)
	h.pass(t)

	run := h.only(t)
	if run.State != schedule.RunRunning || run.AgentState != "working" || run.AgentEvent != "UserPromptSubmit" {
		t.Errorf("after a later empty read the run is %s with agent %q/%q, want running, its working kept",
			run.State, run.AgentState, run.AgentEvent)
	}
}

// A RUN NOT PROVED RUNNING BY ITS START BOUND FAILS, AND ITS WORKSPACE IS NEVER REMOVED WITHOUT
// ITS GUARD: one whose start was never proved may have run its agent, so its guarded removal
// is asked once it runs, and nothing is asked before.
func TestAStartTimeoutNeverRemovesWithoutTheGuard(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	h.clock.set(slot)
	h.pass(t)

	run := h.only(t)

	h.clock.set(run.StartBy.Add(time.Second))
	h.pass(t)

	run = h.only(t)
	if run.State != schedule.RunEnded || run.Reason != schedule.ReasonStartTimeout || run.Removal != "" ||
		run.RemoveAfter.IsZero() {
		t.Fatalf("past its start bound the run is %+v, want ended start_timeout, its removal due and not asked", run)
	}

	before, err := h.a.Workspace(ctx, run.WorkspaceID)
	if err != nil || before.Request != workspace.RequestNone {
		t.Fatalf("a workspace whose start was never proved asks %q (%v), want nothing", before.Request, err)
	}

	h.running(t, run)
	h.clock.set(run.StartBy.Add(time.Minute))
	h.pass(t)

	after, err := h.a.Workspace(ctx, run.WorkspaceID)
	if err != nil || !after.GuardedRemoval() || after.RequestedBy != "schedule:"+h.s.ID {
		t.Errorf("once running the workspace asks %q guarded %t by %q (%v), want its schedule's guarded removal",
			after.Request, after.RequestGuarded, after.RequestedBy, err)
	}

	if run = h.only(t); run.Removal != schedule.RemovalRequested {
		t.Errorf("the run's removal is %q, want asked", run.Removal)
	}
}

// A RUN FIRED BEFORE ITS SCHEDULE WAS DELETED STARTS NOTHING, and a run that started nothing
// gives back the day's run its quotas counted.
func TestARunOfADeletedScheduleStartsNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	h.access.set(errors.New("github: timeout"))
	h.clock.set(slot)
	h.pass(t)

	if run := h.only(t); run.State != schedule.RunFiring || !run.Admitted {
		t.Fatalf("an unproved run is %+v, want held firing and admitted", run)
	}

	s, err := h.a.Schedule(ctx, h.s.ID)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := h.a.EditSchedule(ctx, s.ID, s.Epoch, func(s *schedule.Schedule) error {
		s.DeletedAt = slot.Add(time.Minute)

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	h.access.set(nil)
	h.clock.set(slot.Add(2 * time.Minute))
	h.pass(t)

	run := h.only(t)
	if run.State != schedule.RunEnded || run.Reason != schedule.ReasonScheduleDeleted || run.WorkspaceID != "" ||
		run.Admitted {
		t.Errorf("a run of a deleted schedule is %+v, want ended schedule_deleted, no workspace, not counted", run)
	}
}

// WHAT IS ITS OWNER'S ACT: a workspace suspended, removed, or resumed onto another compute is
// no longer the run's to carry.
func TestWhatIsItsOwnersAct(t *testing.T) {
	t.Parallel()

	run := schedule.Run{ComputeID: "c1"}

	for state, want := range map[workspace.State]bool{
		workspace.StateRunning: false, workspace.StateCreating: false, workspace.StateResuming: false,
		workspace.StateSuspending: true, workspace.StateSuspended: true, workspace.StateDestroying: true,
		workspace.StateDestroyed: true,
	} {
		if got := ownersAct(run, workspace.Workspace{State: state, CurrentCompute: "c1"}); got != want {
			t.Errorf("a workspace %s on the run's compute is its owner's act: %t, want %t", state, got, want)
		}
	}

	if !ownersAct(run, workspace.Workspace{State: workspace.StateRunning, CurrentCompute: "c2"}) {
		t.Errorf("a workspace running on another compute is not its owner's act, want it to be")
	}

	if ownersAct(schedule.Run{}, workspace.Workspace{State: workspace.StateRunning, CurrentCompute: "c2"}) {
		t.Errorf("a run never seen running counts its workspace's compute as another's")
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

	after, err := h.a.Workspace(t.Context(), run.WorkspaceID)
	if err != nil || !after.GuardedRemoval() || after.RequestedBy != "schedule:"+h.s.ID {
		t.Errorf("the kept workspace asks %q guarded %t by %q (%v), want its schedule's guarded removal",
			after.Request, after.RequestGuarded, after.RequestedBy, err)
	}
}

// endRunning ends h's one run, running, with outcome by the controller's own ending: what a
// pass after its agent finished or its time limit passed would leave.
func (h *harness) endRunning(t *testing.T, slot time.Time, agent Agent, at time.Duration) workspace.Workspace {
	t.Helper()

	h.clock.set(slot)
	h.pass(t)
	ws := h.running(t, h.only(t))

	h.clock.set(slot.Add(time.Minute))
	h.pass(t)

	h.agents.set(agent)
	h.clock.set(slot.Add(at))
	h.pass(t)

	return ws
}

// A TIMED-OUT RUN WHOSE REMOVAL WAS REFUSED SUSPENDS ITS WORKSPACE, which stops its agent and
// keeps the work the refusal protected; and a removal already refused is never asked again
// over the refusal, by this controller or a successor.
func TestATimedOutRunsRefusedRemovalSuspendsItsWorkspace(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	ws := h.endRunning(t, slot, Agent{Read: true, State: "working", At: slot.Add(3 * time.Minute)}, 62*time.Minute)
	h.pass(t)

	run := h.only(t)
	if run.Outcome != schedule.OutcomeTimedOut || run.Removal != schedule.RemovalRequested || run.Suspension != "" {
		t.Fatalf("a timed-out destroy run is %+v, want its guarded removal asked and no suspend yet", run)
	}

	asked, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	// ITS GUEST SAYS THE CHECKOUT HOLDS UNSAVED WORK: the removal is refused.
	if err := h.a.RefuseRemoval(ctx, ws.ID, asked.Epoch, workspace.RemovalUnsaved); err != nil {
		t.Fatalf("RefuseRemoval: %v", err)
	}

	h.clock.set(slot.Add(63 * time.Minute))
	h.pass(t)

	run = h.only(t)
	after, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if run.Removal != schedule.RemovalRefused || run.RemovalDetail != string(workspace.RemovalUnsaved) ||
		run.Suspension != schedule.SuspensionRequested || after.Request != workspace.RequestSuspend ||
		after.RequestedBy != "schedule:"+h.s.ID {
		t.Errorf("after the refusal the run is %+v and its workspace asks %q by %q, want the refusal recorded and "+
			"its suspend asked", run, after.Request, after.RequestedBy)
	}
}

// A REMOVAL THE WORKSPACE ALREADY REFUSED IS RECORDED AS REFUSED, never asked again: a
// successor that finds the run's removal due after its predecessor asked it, and the guest
// refused it, leaves the workspace with its owner.
func TestARefusedRemovalIsNeverAskedAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndKeepHours, 1)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	ws := h.endRunning(t, slot, Agent{Read: true, State: "finished", At: slot.Add(3 * time.Minute)},
		5*time.Minute)
	h.pass(t)

	run := h.only(t)
	if run.State != schedule.RunEnded || run.RemoveAfter.IsZero() {
		t.Fatalf("the kept run is %+v, want ended with its removal due later", run)
	}

	// THE PREDECESSOR ASKED IT AND DIED BEFORE IT RECORDED SO; THE GUEST REFUSED IT.
	if err := h.req.Remove(ctx, ws.ID, "schedule:"+h.s.ID, true); err != nil {
		t.Fatal(err)
	}

	asked, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.a.RefuseRemoval(ctx, ws.ID, asked.Epoch, workspace.RemovalUnsaved); err != nil {
		t.Fatal(err)
	}

	h.clock.set(run.RemoveAfter.Add(time.Minute))
	h.pass(t)

	run = h.only(t)
	after, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if run.Removal != schedule.RemovalRefused || after.Request != workspace.RequestNone {
		t.Errorf("a removal refused before it was due reads %q and the workspace asks %q, want refused and "+
			"nothing asked again", run.Removal, after.Request)
	}
}

// A SUSPEND RECORDED DUE IS CARRIED BY WHOEVER PASSES NEXT: the run's end records it before
// anything is asked, so a controller that stopped between the two leaves it to its successor.
func TestADueSuspendIsCarriedByTheNextPass(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndKeep, 0)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	ws := h.endRunning(t, slot, Agent{Read: true, State: "finished", At: slot.Add(3 * time.Minute)},
		5*time.Minute)
	h.pass(t)

	run := h.only(t)
	if run.State != schedule.RunEnded || run.Suspension != "" {
		t.Fatalf("a finished kept run is %+v, want ended and nothing suspended", run)
	}

	// AS A RUN ITS TIME LIMIT ENDED WOULD BE LEFT by a controller that stopped after its end.
	if _, err := h.a.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
		r.Suspension = schedule.SuspensionDue

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	successor, err := New(Deps{Alloc: h.a, Proofs: h.req, Removals: h.req, Agents: h.agents, Branches: branches{},
		PullRequests: pulls{}, Homes: true, Settings: h.c.settings}, WithClock(h.clock.now))
	if err != nil {
		t.Fatal(err)
	}

	if err := successor.Pass(ctx); err != nil {
		t.Fatal(err)
	}

	after, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if run = h.only(t); run.Suspension != schedule.SuspensionRequested || after.Request != workspace.RequestSuspend {
		t.Errorf("a due suspend is %q and the workspace asks %q, want it asked by the successor's first pass",
			run.Suspension, after.Request)
	}
}

// A MISSED STRETCH AND THE SLOT STILL WITHIN ITS GRACE ARE FIRED IN ONE PASS, the slot's
// workspace created in it: a controller back from a long stop never waits a pass more.
func TestAMissedStretchAndItsEligibleSlotFireInOnePass(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)

	h.clock.set(time.Date(2026, 12, 5, 9, 1, 0, 0, time.UTC))
	h.pass(t)

	runs, err := h.a.ScheduleRuns(t.Context(), h.s.ID, 10)
	if err != nil || len(runs) != 2 {
		t.Fatalf("one pass after a missed stretch recorded %d runs (%v), want the stretch and its slot", len(runs), err)
	}

	states := map[schedule.Outcome]schedule.RunState{}
	for _, r := range runs {
		states[r.Outcome] = r.State
	}

	if states[schedule.OutcomeMissed] != schedule.RunEnded || states[""] != schedule.RunStarting {
		t.Errorf("the pass left %+v, want the stretch missed and the slot's workspace created", runs)
	}
}

// timedOut is h's one run ended by its time limit, its workspace's suspend due, the pass that
// would ask it not yet run: what a kept run's end leaves.
func (h *harness) timedOut(t *testing.T, slot time.Time) workspace.Workspace {
	t.Helper()

	h.clock.set(slot)
	h.pass(t)
	ws := h.running(t, h.only(t))

	h.clock.set(slot.Add(time.Minute))
	h.pass(t)

	h.agents.set(Agent{Read: true, State: "working", At: slot.Add(3 * time.Minute)})
	h.clock.set(slot.Add(62 * time.Minute))
	h.pass(t)

	return ws
}

// A SUSPEND IS NEVER GIVEN UP FOR A HOST THAT CANNOT SAY NOW: one drained, or out of contact,
// keeps the suspend due, asked again once its host is back; only a host that said it cannot
// suspend refuses it for good.
func TestASuspendWaitsOnADrainedHostAndIsAskedOnceItReturns(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndKeep, 0)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	h.clock.set(slot)
	h.pass(t)
	ws := h.running(t, h.only(t))

	h.clock.set(slot.Add(time.Minute))
	h.pass(t)

	if err := h.a.NodeDraining(ctx, host, h.epoch, ""); err != nil {
		t.Fatalf("NodeDraining: %v", err)
	}

	h.agents.set(Agent{Read: true, State: "working", At: slot.Add(3 * time.Minute)})
	h.clock.set(slot.Add(62 * time.Minute))
	h.pass(t)
	h.pass(t)
	h.pass(t)

	if run := h.only(t); run.Outcome != schedule.OutcomeTimedOut || run.Suspension != schedule.SuspensionDue {
		t.Fatalf("on a drained host the timed-out run is %+v, want its suspend still due", run)
	}

	if _, err := h.a.RegisterNode(ctx, alloc.NodeRegistration{
		Name: host, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
		WireMax: nodeapi.Version, WireVersion: nodeapi.Version, RunsWorkspaces: true, BuildsGoldens: true,
		SuspendsWorkspaces: true, GoldenStore: store,
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	h.pass(t)

	after, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if run := h.only(t); run.Suspension != schedule.SuspensionRequested || after.Request != workspace.RequestSuspend {
		t.Errorf("once its host is back the run's suspend is %q and its workspace asks %q, want it asked",
			run.Suspension, after.Request)
	}
}

// A SUSPEND UNDER WAY IS NEVER DONE, AND ONE ITS WORKSPACE ABORTED IS ASKED AGAIN: a pass that
// finds the workspace suspending waits, and once the node proves the suspend failed and its
// VMM resumed, the next pass asks again. What the workspace shows decides, never that it was
// once asked.
func TestASuspendUnderWayWaitsAndAnAbortedOneIsAskedAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndKeep, 0)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	ws := h.timedOut(t, slot)
	h.pass(t)

	if run := h.only(t); run.Suspension != schedule.SuspensionRequested {
		t.Fatalf("the timed-out run's suspend is %q, want asked", run.Suspension)
	}

	asked, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	gen, err := h.a.BeginSuspend(ctx, ws.ID, asked.Epoch)
	if err != nil {
		t.Fatalf("BeginSuspend: %v", err)
	}

	// A PASS WHILE IT IS SUSPENDING WAITS.
	h.pass(t)

	if run := h.only(t); run.Suspension != schedule.SuspensionRequested {
		t.Fatalf("while its workspace is suspending the run's suspend is %q, want still asked", run.Suspension)
	}

	suspending, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	// THE NODE COULD NOT SUSPEND IT, AND PROVED ITS VMM RESUMED: running again, nothing asked.
	if err := h.a.AbortSuspend(ctx, ws.ID, suspending.Epoch, gen.ID, true, "the node could not suspend it"); err != nil {
		t.Fatalf("AbortSuspend: %v", err)
	}

	h.pass(t)

	again, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if run := h.only(t); run.Suspension != schedule.SuspensionRequested || again.State != workspace.StateRunning ||
		again.Request != workspace.RequestSuspend || again.RequestedBy != "schedule:"+h.s.ID {
		t.Errorf("after its suspend was aborted the run's suspend is %q and its workspace is %s asking %q by %q, "+
			"want it asked again", run.Suspension, again.State, again.Request, again.RequestedBy)
	}
}

// A HOST THAT SAYS IT CANNOT SUSPEND LEAVES THE SUSPEND OPEN, recorded refused and asked again
// once askAgainEvery has passed: a host's capability changes with a restart or an upgrade.
func TestASuspendItsHostCannotTakeIsAskedAgainLater(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndKeep, 0)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	register := func(suspends bool) {
		t.Helper()

		if _, err := h.a.RegisterNode(ctx, alloc.NodeRegistration{
			Name: host, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB, WireMin: 12,
			WireMax: nodeapi.Version, WireVersion: nodeapi.Version, RunsWorkspaces: true, BuildsGoldens: true,
			SuspendsWorkspaces: suspends, GoldenStore: store,
		}); err != nil {
			t.Fatalf("RegisterNode: %v", err)
		}
	}

	h.clock.set(slot)
	h.pass(t)
	ws := h.running(t, h.only(t))

	h.clock.set(slot.Add(time.Minute))
	h.pass(t)

	register(false)

	h.agents.set(Agent{Read: true, State: "working", At: slot.Add(3 * time.Minute)})
	h.clock.set(slot.Add(62 * time.Minute))
	h.pass(t)
	h.pass(t)

	if run := h.only(t); run.Outcome != schedule.OutcomeTimedOut || run.Suspension != schedule.SuspensionRefused {
		t.Fatalf("on a host that cannot suspend the timed-out run is %+v, want its suspend refused", run)
	}

	register(true)

	// NOT ASKED AGAIN BEFORE ITS TIME, then asked.
	h.clock.set(slot.Add(65 * time.Minute))
	h.pass(t)

	if run := h.only(t); run.Suspension != schedule.SuspensionRefused {
		t.Fatalf("before askAgainEvery the run's suspend is %q, want still refused", run.Suspension)
	}

	h.clock.set(slot.Add(62*time.Minute + askAgainEvery + time.Minute))
	h.pass(t)

	after, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if run := h.only(t); run.Suspension != schedule.SuspensionRequested || after.Request != workspace.RequestSuspend {
		t.Errorf("once its host can suspend the run's suspend is %q and its workspace asks %q, want it asked",
			run.Suspension, after.Request)
	}
}

// A REMOVAL REFUSED BECAUSE ITS CHECKOUT COULD NOT BE READ IS COULD-NOT-TELL: never recorded
// as a refusal, it is asked again once askAgainEvery has passed; only unsaved work refuses it.
func TestAnUnreadRemovalIsAskedAgainLater(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	ws := h.endRunning(t, slot, Agent{Read: true, State: "finished", At: slot.Add(3 * time.Minute)},
		5*time.Minute)
	h.pass(t)

	run := h.only(t)
	if run.Removal != schedule.RemovalRequested {
		t.Fatalf("a finished destroy run's removal is %q, want asked", run.Removal)
	}

	asked, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.a.RefuseRemoval(ctx, ws.ID, asked.Epoch, workspace.RemovalUnread); err != nil {
		t.Fatal(err)
	}

	h.clock.set(slot.Add(6 * time.Minute))
	h.pass(t)

	if run = h.only(t); run.Removal != "" || run.RemovalDetail != string(workspace.RemovalUnread) ||
		!run.RemoveAfter.Equal(slot.Add(6*time.Minute).Add(10*time.Minute)) {
		t.Fatalf("after an unread refusal the run's removal is %q (%q), due %v; want due again in ten minutes",
			run.Removal, run.RemovalDetail, run.RemoveAfter)
	}

	h.clock.set(run.RemoveAfter.Add(-time.Second))
	h.pass(t)

	if before, err := h.a.Workspace(ctx, ws.ID); err != nil || before.Request != workspace.RequestNone {
		t.Fatalf("before its backoff the workspace asks %q (%v), want nothing", before.Request, err)
	}

	h.clock.set(run.RemoveAfter.Add(time.Second))
	h.pass(t)

	after, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if run = h.only(t); run.Removal != schedule.RemovalRequested || !after.GuardedRemoval() {
		t.Errorf("past its backoff the run's removal is %q and its workspace guarded %t, want asked again",
			run.Removal, after.GuardedRemoval())
	}
}

// A RUN ENDED BEFORE ITS WORKSPACE RAN TAKES ITS TASK WITH IT: a launch sent after asks its
// agent nothing, with no run to bound it.
func TestARunEndedBeforeItsWorkspaceRanTakesItsTask(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	h.clock.set(slot)
	h.pass(t)

	run := h.only(t)
	if _, _, found, err := h.a.WorkspaceTask(ctx, run.WorkspaceID); err != nil || !found {
		t.Fatalf("a starting run's workspace has its task %t (%v), want it", found, err)
	}

	h.clock.set(run.StartBy.Add(time.Second))
	h.pass(t)

	if run = h.only(t); run.State != schedule.RunEnded || run.Reason != schedule.ReasonStartTimeout {
		t.Fatalf("past its start bound the run is %+v, want ended start_timeout", run)
	}

	if _, _, found, err := h.a.WorkspaceTask(ctx, run.WorkspaceID); err != nil || found {
		t.Errorf("an ended run's workspace still has its task (%t, %v), want none", found, err)
	}
}

// A TIMED-OUT RUN WHOSE REMOVAL COULD NOT READ ITS CHECKOUT STOPS ITS AGENT MEANWHILE: the
// guest may have started the agent again to settle the removal, so its suspend is due in the
// same write that puts the removal off.
func TestAnUnreadRemovalOfATimedOutRunSuspendsItsWorkspaceMeanwhile(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	ws := h.endRunning(t, slot, Agent{Read: true, State: "working", At: slot.Add(3 * time.Minute)}, 62*time.Minute)
	h.pass(t)

	if run := h.only(t); run.Outcome != schedule.OutcomeTimedOut || run.Removal != schedule.RemovalRequested {
		t.Fatalf("a timed-out destroy run is %+v, want its removal asked", run)
	}

	asked, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.a.RefuseRemoval(ctx, ws.ID, asked.Epoch, workspace.RemovalUnreadAgentRestarted); err != nil {
		t.Fatal(err)
	}

	h.clock.set(slot.Add(63 * time.Minute))
	h.pass(t)

	after, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if run := h.only(t); run.Removal != "" || run.Suspension != schedule.SuspensionRequested ||
		after.Request != workspace.RequestSuspend {
		t.Errorf("after an unread refusal the timed-out run's removal is %q, its suspend %q, its workspace asks %q; "+
			"want the removal put off and the suspend asked", run.Removal, run.Suspension, after.Request)
	}
}

// A REMOVAL DUE WHILE ITS WORKSPACE IS SUSPENDING WAITS, whoever asked the suspend, and is
// asked once a suspend that aborted leaves the workspace running again.
func TestADueRemovalWaitsOnASuspendUnderWay(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndKeepHours, 1)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	ws := h.endRunning(t, slot, Agent{Read: true, State: "finished", At: slot.Add(3 * time.Minute)},
		5*time.Minute)
	h.pass(t)

	run := h.only(t)
	if run.State != schedule.RunEnded || run.RemoveAfter.IsZero() {
		t.Fatalf("the kept run is %+v, want ended with its removal due later", run)
	}

	// ITS OWNER SUSPENDS IT JUST BEFORE ITS HOURS PASS.
	if err := h.req.Request(ctx, ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatal(err)
	}

	asked, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	gen, err := h.a.BeginSuspend(ctx, ws.ID, asked.Epoch)
	if err != nil {
		t.Fatalf("BeginSuspend: %v", err)
	}

	h.clock.set(run.RemoveAfter.Add(time.Minute))
	h.pass(t)

	if run = h.only(t); run.Removal != "" {
		t.Fatalf("a removal due while its workspace suspends reads %q, want still due", run.Removal)
	}

	suspending, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.a.AbortSuspend(ctx, ws.ID, suspending.Epoch, gen.ID, true, "the node could not suspend it"); err != nil {
		t.Fatalf("AbortSuspend: %v", err)
	}

	h.pass(t)

	after, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if run = h.only(t); run.Removal != schedule.RemovalRequested || !after.GuardedRemoval() {
		t.Errorf("once the suspend aborted the run's removal is %q and its workspace guarded %t, want asked",
			run.Removal, after.GuardedRemoval())
	}
}

// WHAT IS A STOPPED AGENT: a workspace suspended, being or been removed, failed, recovering
// from its compute's proved end, or running on another compute; never one whose suspend or
// resume is under way, nor one recovering that still holds the run's compute.
func TestWhatIsAStoppedAgent(t *testing.T) {
	t.Parallel()

	run := schedule.Run{ComputeID: "c1"}

	for name, c := range map[string]struct {
		ws   workspace.Workspace
		want bool
	}{
		"running on its compute":    {workspace.Workspace{State: workspace.StateRunning, CurrentCompute: "c1"}, false},
		"suspending":                {workspace.Workspace{State: workspace.StateSuspending, CurrentCompute: "c1"}, false},
		"resuming":                  {workspace.Workspace{State: workspace.StateResuming}, false},
		"creating":                  {workspace.Workspace{State: workspace.StateCreating, CurrentCompute: "c1"}, false},
		"recovering, compute held":  {workspace.Workspace{State: workspace.StateNeedsRecovery, CurrentCompute: "c1"}, false},
		"recovering, compute ended": {workspace.Workspace{State: workspace.StateNeedsRecovery}, true},
		"suspended":                 {workspace.Workspace{State: workspace.StateSuspended}, true},
		"being removed":             {workspace.Workspace{State: workspace.StateDestroying}, true},
		"removed":                   {workspace.Workspace{State: workspace.StateDestroyed}, true},
		"failed":                    {workspace.Workspace{State: workspace.StateFailed}, true},
		"running on another":        {workspace.Workspace{State: workspace.StateRunning, CurrentCompute: "c2"}, true},
	} {
		if got := stopped(run, c.ws); got != c.want {
			t.Errorf("%s: stopped %t, want %t", name, got, c.want)
		}
	}
}

// A REMOVAL WHOSE CHECKOUT STAYS UNREADABLE IS ASKED AGAIN ONLY FOR A WHILE: each ask freezes a
// checkout its owner may be working in, so an hour after its run ended the refusal is recorded.
func TestAnUnreadRemovalIsRecordedOnceItsWhileHasPassed(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	ws := h.endRunning(t, slot, Agent{Read: true, State: "finished", At: slot.Add(3 * time.Minute)},
		5*time.Minute)
	h.pass(t)

	run := h.only(t)
	if run.Removal != schedule.RemovalRequested {
		t.Fatalf("a finished destroy run's removal is %q, want asked", run.Removal)
	}

	asked, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.a.RefuseRemoval(ctx, ws.ID, asked.Epoch, workspace.RemovalUnread); err != nil {
		t.Fatal(err)
	}

	h.clock.set(run.EndedAt.Add(61 * time.Minute))
	h.pass(t)

	if run = h.only(t); run.Removal != schedule.RemovalRefused || run.RemovalDetail != string(workspace.RemovalUnread) {
		t.Errorf("an hour after its run ended an unread removal reads %q (%q), want recorded refused", run.Removal,
			run.RemovalDetail)
	}
}

// A RETRY OF AN UNREAD REFUSAL DUE PAST ITS HOUR IS NEVER ASKED: a refusal just inside the hour
// puts the removal off past it, and the pass that finds it due then records the refusal.
func TestAnUnreadRetryDuePastItsHourIsRecordedNotAsked(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndDestroy, 0)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	ws := h.endRunning(t, slot, Agent{Read: true, State: "finished", At: slot.Add(3 * time.Minute)},
		5*time.Minute)
	h.pass(t)

	run := h.only(t)

	asked, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.a.RefuseRemoval(ctx, ws.ID, asked.Epoch, workspace.RemovalUnread); err != nil {
		t.Fatal(err)
	}

	h.clock.set(run.EndedAt.Add(59 * time.Minute))
	h.pass(t)

	if run = h.only(t); run.Removal != "" || !run.RemoveAfter.After(run.EndedAt.Add(time.Hour)) {
		t.Fatalf("a refusal inside its hour leaves the removal %q due %v, want put off past the hour", run.Removal,
			run.RemoveAfter)
	}

	h.clock.set(run.RemoveAfter.Add(time.Second))
	h.pass(t)

	after, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if run = h.only(t); run.Removal != schedule.RemovalRefused || after.Request != workspace.RequestNone {
		t.Errorf("a retry due past its hour reads %q and its workspace asks %q, want the refusal recorded and "+
			"nothing asked", run.Removal, after.Request)
	}
}

// A SUSPEND OPEN ON A WORKSPACE RECOVERING IS DONE ONCE ITS COMPUTE IS PROVED GONE, not before:
// the recovery keeps the compute's id, and only the compute's own proof says it runs nothing.
func TestASuspendOnARecoveringWorkspaceIsDoneOnceItsComputeIsGone(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndKeep, 0)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	ws := h.timedOut(t, slot)
	h.pass(t)

	asked, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	gen, err := h.a.BeginSuspend(ctx, ws.ID, asked.Epoch)
	if err != nil {
		t.Fatalf("BeginSuspend: %v", err)
	}

	suspending, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	// THE NODE COULD NOT PROVE ITS VMM RESUMED: the workspace needs recovery, its compute held.
	if err := h.a.AbortSuspend(ctx, ws.ID, suspending.Epoch, gen.ID, false, "not proved resumed"); err != nil {
		t.Fatalf("AbortSuspend: %v", err)
	}

	h.pass(t)

	recovering, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if run := h.only(t); recovering.State != workspace.StateNeedsRecovery || recovering.CurrentCompute == "" ||
		run.Suspension != schedule.SuspensionRequested {
		t.Fatalf("a recovering workspace holding its compute is %s on %q, the run's suspend %q; want it held open",
			recovering.State, recovering.CurrentCompute, run.Suspension)
	}

	cmp, err := h.a.WorkspaceCompute(ctx, recovering.CurrentCompute)
	if err != nil {
		t.Fatal(err)
	}

	if err := h.a.MarkComputeGone(ctx, cmp.ID, cmp.Epoch, workspace.ProofTeardownStopped, ""); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	h.pass(t)

	if run := h.only(t); run.Suspension != schedule.SuspensionDone {
		t.Errorf("once its compute is proved gone the run's suspend is %q, want done", run.Suspension)
	}
}

// A DEPLOYMENT WITH NO SEALING KEY REFUSES A TIMED-OUT RUN'S SUSPEND, AND THE RUN SAYS SO
// RATHER THAN ASK EVERY PASS: recorded refused, asked again only once askAgainEvery has passed,
// in case an operator makes a key (#514).
func TestASuspendWithNoSealingKeyIsRefusedNotAskedEveryPass(t *testing.T) {
	t.Parallel()

	h := newHarnessSealed(t, schedule.EndKeep, 0, false)
	ctx := t.Context()
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	ws := h.timedOut(t, slot)
	h.pass(t)

	after, err := h.a.Workspace(ctx, ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if run := h.only(t); run.Outcome != schedule.OutcomeTimedOut || run.Suspension != schedule.SuspensionRefused ||
		after.Request != workspace.RequestNone {
		t.Fatalf("with no sealing key the timed-out run is %+v and its workspace asks %q; want its suspend "+
			"recorded refused and nothing asked", run, after.Request)
	}

	// AN OPERATOR MAKES A KEY, AND THE NEXT ASK, PAST ITS TIME, IS TAKEN.
	if err := h.a.RegisterSealingKey(ctx, strings.Repeat("2", 32), strings.Repeat("b", 64), "test"); err != nil {
		t.Fatal(err)
	}

	h.clock.set(slot.Add(62*time.Minute + askAgainEvery + time.Minute))
	h.pass(t)

	if run := h.only(t); run.Suspension != schedule.SuspensionRequested {
		t.Errorf("once a key is made the run's suspend is %q, want asked", run.Suspension)
	}
}

// AN ATTEMPT THAT REPLACED ONE THAT ENDED AS IT BEGAN IS AN AGENT STARTED AGAIN (#1464): its start's
// own fallback counted no restart, but the run is never failed as one whose agent did not start.
func TestAReplacedAttemptIsNeverFailedAsNotStarted(t *testing.T) {
	t.Parallel()

	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	for _, replaced := range []bool{true, false} {
		h := newHarness(t, schedule.EndKeep, 0)

		h.clock.set(slot)
		h.pass(t)
		h.running(t, h.only(t))

		h.clock.set(slot.Add(time.Minute))
		h.pass(t)

		h.agents.set(Agent{Read: true, Session: "up", State: "none", Replaced: replaced})
		h.clock.set(slot.Add(13 * time.Minute))
		h.pass(t)
		h.clock.set(slot.Add(14 * time.Minute))
		h.pass(t)

		run := h.only(t)
		if failed := run.Outcome == schedule.OutcomeFailed && run.Reason == schedule.ReasonAgentNotStarted; failed == replaced ||
			replaced && run.State != schedule.RunRunning {
			t.Errorf("replaced %t: the run is %s/%s/%s past the window", replaced, run.State, run.Outcome, run.Reason)
		}
	}
}

// A FINISH ITS GUEST LATCHED BEFORE ITS AGENT WAS STARTED AGAIN ENDS THE RUN FINISHED (#1464), though
// the attempt that runs now has recorded nothing, or something else: a finish, a crash and a
// restart between two reads is never lost.
func TestAFinishLatchedAcrossARestartEndsTheRun(t *testing.T) {
	t.Parallel()

	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	finished := slot.Add(4 * time.Minute)

	for name, agent := range map[string]Agent{
		"its new attempt recorded nothing": {Read: true, Session: "up", State: "none", Restarts: 1,
			FinishedAttempt: strings.Repeat("4b", 16), FinishedAt: finished},
		"its new attempt is working": {Read: true, Session: "up", State: "working", Event: "UserPromptSubmit",
			At: slot.Add(5 * time.Minute), Restarts: 1, FinishedAttempt: strings.Repeat("4b", 16), FinishedAt: finished},
		// A FINISH, A RESTART AND A SECOND CRASH: its supervisor starting it again holds nothing back.
		"its new attempt crashed too": {Read: true, Session: "restarting", State: "none", Restarts: 1,
			FinishedAttempt: strings.Repeat("4b", 16), FinishedAt: finished},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t, schedule.EndKeep, 0)

			h.clock.set(slot)
			h.pass(t)
			h.running(t, h.only(t))

			h.clock.set(slot.Add(time.Minute))
			h.pass(t)

			h.agents.set(agent)
			h.clock.set(slot.Add(6 * time.Minute))
			h.pass(t)

			run := h.only(t)
			if run.Outcome != schedule.OutcomeFinished || run.State == schedule.RunRunning ||
				run.AgentState != "finished" || !run.AgentAt.Equal(finished) || run.AgentRestarts != 1 {
				t.Errorf("a run whose finish was latched is %s/%s, its agent %q at %v, %d restarts", run.State,
					run.Outcome, run.AgentState, run.AgentAt, run.AgentRestarts)
			}
		})
	}
}

// A RUN'S RECORD SAYS ITS AGENT WAS STARTED AGAIN (#1464): the most restarts its guest's supervisor
// was seen to count, never fewer on a later read, and each start its owner asked counted once by
// its identity, however many reads see it.
func TestARunsRecordSaysItsAgentWasStartedAgain(t *testing.T) {
	t.Parallel()

	h := newHarness(t, schedule.EndKeep, 0)
	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	working := Agent{Read: true, Session: "up", State: "working", Event: "UserPromptSubmit", At: slot.Add(time.Minute)}

	h.clock.set(slot)
	h.pass(t)
	h.running(t, h.only(t))

	h.clock.set(slot.Add(time.Minute))
	h.pass(t)

	steps := []struct {
		restarts         int
		request, outcome string
		wantRestarts     int
		wantOwnerStarts  int
	}{
		{restarts: 2, wantRestarts: 2},
		{restarts: 1, wantRestarts: 2},
		{restarts: 2, request: strings.Repeat("9c", 16), wantRestarts: 2, wantOwnerStarts: 1},
		{restarts: 2, request: strings.Repeat("9c", 16), wantRestarts: 2, wantOwnerStarts: 1},
		// MORE RESTARTS, THE SAME START: the start counted once.
		{restarts: 3, request: strings.Repeat("9c", 16), wantRestarts: 3, wantOwnerStarts: 1},
		{restarts: 3, request: strings.Repeat("7d", 16), wantRestarts: 3, wantOwnerStarts: 2},
		// A NEW START BESIDE FEWER RESTARTS: the most kept.
		{restarts: 1, request: strings.Repeat("5e", 16), wantRestarts: 3, wantOwnerStarts: 3},
		// A START THAT STARTED NOTHING, OR IS STILL UNDER WAY, IS NO START OF IT: never counted.
		{restarts: 3, request: strings.Repeat("6f", 16), outcome: "not_started", wantRestarts: 3,
			wantOwnerStarts: 3},
		{restarts: 3, request: strings.Repeat("8a", 16), outcome: "starting", wantRestarts: 3, wantOwnerStarts: 3},
		{restarts: 3, request: strings.Repeat("8a", 16), outcome: "ended", wantRestarts: 3, wantOwnerStarts: 4},
	}

	for i, s := range steps {
		// A CONTROLLER THAT TAKES OVER (#1464): from the fourth step on, another reads the same
		// ledger, its memory empty, and never counts a start the first counted.
		if i == 3 {
			c, err := New(Deps{Alloc: h.a, Proofs: h.req, Removals: h.req, Agents: h.agents, Branches: branches{},
				PullRequests: pulls{}, Homes: true, Settings: config.ScheduleSettings{Timezone: "UTC",
					MaxPerOwner: 10, ConcurrentRuns: 2, RunsPerDay: 24, Grace: 15 * time.Minute}},
				WithClock(h.clock.now))
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			h.c = c
		}

		agent := working
		agent.Restarts, agent.StartRequest, agent.StartOutcome = s.restarts, s.request, s.outcome
		if s.request != "" && s.outcome == "" {
			agent.StartOutcome = "started"
		}

		h.agents.set(agent)
		h.clock.set(slot.Add(time.Duration(i+2) * time.Minute))
		h.pass(t)

		if run := h.only(t); run.AgentRestarts != s.wantRestarts || run.AgentOwnerStarts != s.wantOwnerStarts ||
			s.request != "" && (s.outcome == "" || s.outcome == "ended") && run.AgentOwnerStartRequest != s.request {
			t.Errorf("step %d: the run records %d restarts and %d owner's starts (last %q), want %d and %d", i,
				run.AgentRestarts, run.AgentOwnerStarts, run.AgentOwnerStartRequest, s.wantRestarts, s.wantOwnerStarts)
		}
	}
}

// A RUN WHOSE OWN ATTEMPT RECORDED IT FINISHED IS RECORDED AS ITS HOOKS SAID (#1464), its event and
// time kept, whatever finish was latched beside it.
func TestAnAttemptsOwnFinishedOutranksALatch(t *testing.T) {
	t.Parallel()

	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	own := slot.Add(5 * time.Minute)

	h := newHarness(t, schedule.EndKeep, 0)

	h.clock.set(slot)
	h.pass(t)
	h.running(t, h.only(t))

	h.clock.set(slot.Add(time.Minute))
	h.pass(t)

	h.agents.set(Agent{Read: true, Session: "restarting", State: "finished", Event: "Stop", At: own, Restarts: 1,
		FinishedAttempt: strings.Repeat("4b", 16), FinishedAt: slot.Add(6 * time.Minute)})
	h.clock.set(slot.Add(7 * time.Minute))
	h.pass(t)

	if run := h.only(t); run.Outcome != schedule.OutcomeFinished || run.AgentEvent != "Stop" || !run.AgentAt.Equal(own) {
		t.Errorf("a run whose attempt recorded it finished is %s, its agent %q at %v, want finished, Stop at %v",
			run.Outcome, run.AgentEvent, run.AgentAt, own)
	}
}

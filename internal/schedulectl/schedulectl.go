// Package schedulectl is the control plane's schedule controller (#1321): it fires each
// schedule's due slot once, carries each run from firing to ended one bounded step a pass,
// and ends each run's workspace by its schedule's policy. Every decision is the ledger's,
// through internal/alloc, in a transaction of its own; every proof, read and request that
// leaves the process happens outside one. A controller stopped at any point leaves the
// ledger in a state its successor carries on from.
//
// What a guest says (its agent's state, its checkout's branch) decides only its own run's
// end; what GitHub says decides whether a run starts and which pull request it opened.
// Built only by internal/app.
package schedulectl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// Proofs prove a run's owner may still write to its repository, and choose its golden and
// network: workspacectl.Requests.ProveRun.
type Proofs interface {
	ProveRun(ctx context.Context, p workspacectl.RunProof) (alloc.ScheduledStart, error)
}

// Removals ask a workspace's removal: workspacectl.Requests.Remove.
type Removals interface {
	Remove(ctx context.Context, id, by string, guarded bool) error
}

// Agent is what a workspace's agent is doing, as its guest reports it: Read false is a read
// nothing answered, which decides nothing.
type Agent struct {
	Read         bool
	State, Event string
	At           time.Time
}

// AgentStates read a running workspace's agent, bounded, never an error.
type AgentStates interface {
	AgentState(ctx context.Context, ws workspace.Workspace) Agent
}

// Branches read the branch a running workspace's checkout is on, its guest's claim, and
// false when it could not be read.
type Branches interface {
	Branch(ctx context.Context, ws workspace.Workspace) (string, bool)
}

// PullRequest is what GitHub said of a run's branch: whether it is pushed (schedule.Pushed,
// NotPushed or Unknown) and the pull request whose head it is, Number zero for none.
type PullRequest struct {
	Pushed string
	Number int
	URL    string
}

// PullRequests ask GitHub, through the workspaces App, about a branch of a repository by its
// id. Could-not-tell is Pushed Unknown, never an error that ends a run.
type PullRequests interface {
	Find(ctx context.Context, repository string, repositoryID int64, branch string) PullRequest
}

// Controller is the schedule controller.
type Controller struct {
	alloc    *alloc.Allocator
	proofs   Proofs
	removals Removals
	agents   AgentStates
	branches Branches
	prs      PullRequests
	settings config.ScheduleSettings
	homes    bool
	log      *slog.Logger
	now      func() time.Time
	every    time.Duration
}

// Option steers a controller, for internal/app and the harnesses.
type Option func(*Controller)

// WithClock sets the controller's clock.
func WithClock(now func() time.Time) Option { return func(c *Controller) { c.now = now } }

// WithInterval sets how often a pass runs.
func WithInterval(d time.Duration) Option { return func(c *Controller) { c.every = d } }

// Deps are what a controller acts through.
type Deps struct {
	Alloc        *alloc.Allocator
	Proofs       Proofs
	Removals     Removals
	Agents       AgentStates
	Branches     Branches
	PullRequests PullRequests
	// Settings are server.workspaces.schedules in force, and Homes whether the deployment
	// gives workspaces their owners' homes.
	Settings config.ScheduleSettings
	Homes    bool
	Log      *slog.Logger
}

// The controller's bounds.
const (
	// defaultInterval is how often a pass runs.
	defaultInterval = 10 * time.Second
	// dueAtOnce bounds the schedules fired in one pass.
	dueAtOnce = 100
	// agentReadEvery is how often a running run's agent is read.
	agentReadEvery = 30 * time.Second
)

// New is a schedule controller over d.
func New(d Deps, opts ...Option) (*Controller, error) {
	if d.Alloc == nil || d.Proofs == nil || d.Removals == nil || d.Agents == nil || d.Branches == nil ||
		d.PullRequests == nil {
		return nil, errors.New("schedulectl: a controller needs the ledger, proofs, removals, agents, branches " +
			"and pull requests")
	}

	log := d.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	c := &Controller{alloc: d.Alloc, proofs: d.Proofs, removals: d.Removals, agents: d.Agents, branches: d.Branches,
		prs: d.PullRequests, settings: d.Settings, homes: d.Homes, log: log, now: time.Now, every: defaultInterval}

	for _, opt := range opts {
		opt(c)
	}

	return c, nil
}

// Run passes until ctx ends: a background loop, which stops nothing else when a pass fails.
func (c *Controller) Run(ctx context.Context) {
	ticker := time.NewTicker(c.every)
	defer ticker.Stop()

	for {
		if err := c.Pass(ctx); err != nil && ctx.Err() == nil {
			c.log.Warn("a schedules pass did not finish; the next carries on", "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Pass fires every due slot, carries every open run one step, and asks and observes every
// run's workspace's removal. A run's own trouble is logged and stops no other.
func (c *Controller) Pass(ctx context.Context) error {
	if err := c.fireDue(ctx); err != nil {
		return err
	}

	runs, err := c.alloc.OpenScheduleRuns(ctx)
	if err != nil {
		return fmt.Errorf("schedulectl: read the open runs: %w", err)
	}

	for i := range runs {
		if err := c.carry(ctx, runs[i]); err != nil && !errors.Is(err, alloc.ErrFenced) {
			c.log.Warn("a scheduled run was not carried this pass", "run", runs[i].ID, "error", err)
		}
	}

	return c.carryRemovals(ctx)
}

// firing is what a slot is fired by now.
func (c *Controller) firing() alloc.Firing {
	return alloc.Firing{Grace: c.settings.Grace, Homes: c.homes, Quotas: schedule.Quotas{
		Schedules: c.settings.MaxPerOwner, ConcurrentRuns: c.settings.ConcurrentRuns, RunsPerDay: c.settings.RunsPerDay,
	}}
}

// fireDue fires every schedule whose slot has come.
func (c *Controller) fireDue(ctx context.Context) error {
	due, err := c.alloc.DueSchedules(ctx, c.now(), dueAtOnce)
	if err != nil {
		return fmt.Errorf("schedulectl: read the due schedules: %w", err)
	}

	for i := range due {
		run, fired, err := c.alloc.FireSlot(ctx, due[i].ID, c.firing())
		switch {
		case err != nil:
			c.log.Warn("a schedule's slot was not fired; the next pass asks again", "schedule", due[i].ID,
				"error", err)
		case fired:
			c.log.Info("a schedule's slot fired", "schedule", due[i].ID, "run", run.ID, "state", string(run.State),
				"outcome", string(run.Outcome), "reason", string(run.Reason))
		}
	}

	return nil
}

// carry moves run one step.
func (c *Controller) carry(ctx context.Context, run schedule.Run) error {
	switch run.State {
	case schedule.RunFiring:
		return c.start(ctx, run)
	case schedule.RunStarting:
		return c.starting(ctx, run)
	case schedule.RunRunning:
		return c.running(ctx, run)
	case schedule.RunEnding:
		return c.ending(ctx, run)
	}

	return nil
}

// end moves run to ending with outcome and reason, which ending carries out next.
func (c *Controller) end(ctx context.Context, run schedule.Run, outcome schedule.Outcome,
	reason schedule.Reason,
) error {
	_, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
		r.State, r.Outcome, r.Reason = schedule.RunEnding, outcome, reason

		return nil
	})

	return err
}

// close moves a run that never had a workspace straight to ended.
func (c *Controller) close(ctx context.Context, run schedule.Run, outcome schedule.Outcome,
	reason schedule.Reason,
) error {
	_, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
		r.State, r.Outcome, r.Reason = schedule.RunEnded, outcome, reason

		return nil
	})

	return err
}

// start proves a firing run's owner again and creates its workspace. Could-not-tell, and
// no room, hold it until the grace after its slot has passed; a refusal ends it at once.
func (c *Controller) start(ctx context.Context, run schedule.Run) error {
	s, err := c.alloc.Schedule(ctx, run.ScheduleID)
	if err != nil {
		return err
	}

	late := c.now().Sub(run.Slot) > c.settings.Grace
	if run.Manual {
		late = c.now().Sub(run.CreatedAt) > c.settings.Grace
	}

	// A FIRING RUN PAST ITS GRACE NEVER STARTS LATE, a successor's included.
	if late {
		return c.close(ctx, run, schedule.OutcomeFailed, schedule.ReasonStartWindowPassed)
	}

	start, err := c.proofs.ProveRun(ctx, workspacectl.RunProof{Owner: s.Owner, Organisation: s.Organisation,
		Repository: s.Repository, OwnerID: s.OwnerID, OrganisationID: s.OrganisationID, RepositoryID: s.RepositoryID,
		GoldenID: s.GoldenID})

	switch {
	case errors.Is(err, workspacectl.ErrRefusedByGitHub), errors.Is(err, workspacectl.ErrOwnerChanged):
		return c.close(ctx, run, schedule.OutcomeRefused, schedule.ReasonNoWriteAccess)
	case errors.Is(err, workspacectl.ErrNoGolden):
		return c.close(ctx, run, schedule.OutcomeFailed, schedule.ReasonNoGolden)
	case err != nil:
		// COULD-NOT-TELL HOLDS THE RUN FIRING, never refuses it: the next pass asks again,
		// until the grace has passed.
		c.log.Info("a scheduled run's owner could not be proved now; asked again next pass", "run", run.ID,
			"error", err)

		return nil
	}

	start.CreatedBy = "schedule:" + s.ID

	_, ws, err := c.alloc.StartRun(ctx, run.ID, run.Epoch, start)

	switch {
	case errors.Is(err, alloc.ErrOwnerCap):
		return c.close(ctx, run, schedule.OutcomeRefused, schedule.ReasonWorkspaceCap)
	case errors.Is(err, alloc.ErrNoCapacity):
		c.log.Info("no room for a scheduled run's workspace now; asked again next pass", "run", run.ID)

		return nil
	case errors.Is(err, alloc.ErrFenced):
		return err
	case errors.Is(err, alloc.ErrWorkspaceRefused), errors.Is(err, alloc.ErrScheduleRefused):
		c.log.Warn("a scheduled run's workspace was refused", "run", run.ID, "error", err)

		return c.close(ctx, run, schedule.OutcomeFailed, schedule.ReasonWorkspaceFailed)
	case err != nil:
		return err
	}

	c.log.Info("a scheduled run's workspace was created", "run", run.ID, "workspace", ws.ID, "name", ws.Name)

	return nil
}

// starting moves a run to running once its workspace is proved running, fails it when its
// workspace failed or its start bound passed, and removes a workspace that never ran.
func (c *Controller) starting(ctx context.Context, run schedule.Run) error {
	ws, err := c.alloc.Workspace(ctx, run.WorkspaceID)
	if err != nil {
		return err
	}

	switch {
	case ws.State == workspace.StateRunning:
		_, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
			r.State, r.StartedAt = schedule.RunRunning, c.now()

			return nil
		})

		return err
	case ws.State.Terminal():
		return c.close(ctx, run, schedule.OutcomeFailed, schedule.ReasonWorkspaceFailed)
	case c.now().After(run.StartBy):
		// A WORKSPACE THAT NEVER RAN ITS OWNER'S AGENT HOLDS NOTHING OF THEIRS: removed
		// without its guard.
		if err := c.removals.Remove(ctx, ws.ID, "schedule:"+run.ScheduleID, false); err != nil {
			return err
		}

		return c.close(ctx, run, schedule.OutcomeFailed, schedule.ReasonStartTimeout)
	}

	return nil
}

// running reads a running run's agent and ends the run on its guest's finished (recorded
// after the run began), its time limit, its workspace no longer running, or an agent never
// seen taking its prompt.
func (c *Controller) running(ctx context.Context, run schedule.Run) error {
	ws, err := c.alloc.Workspace(ctx, run.WorkspaceID)
	if err != nil {
		return err
	}

	now := c.now()

	if ws.State != workspace.StateRunning {
		// ITS OWNER SUSPENDED OR REMOVED IT: their act, which the policy never undoes.
		return c.close(ctx, run, schedule.OutcomeEndedEarly, "")
	}

	if now.Sub(run.StartedAt) > run.TimeLimit {
		return c.end(ctx, run, schedule.OutcomeTimedOut, "")
	}

	if now.Sub(run.AgentSeenAt) >= agentReadEvery {
		agent := c.agents.AgentState(ctx, ws)

		if agent.Read {
			moved, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
				r.AgentState, r.AgentEvent, r.AgentAt, r.AgentSeenAt = agent.State, agent.Event, agent.At, now

				return nil
			})
			if err != nil {
				return err
			}

			run = moved

			// THE GUEST'S FINISHED ENDS ONLY THIS RUN, and only one its hooks stamped after
			// the run began.
			if agent.State == "finished" && agent.At.After(run.StartedAt) {
				return c.end(ctx, run, schedule.OutcomeFinished, "")
			}
		}
	}

	// AN AGENT NEVER SEEN TAKING ITS PROMPT within its window has not started.
	if now.Sub(run.StartedAt) > schedule.AgentStartWindow && !run.AgentAt.After(run.StartedAt) {
		return c.end(ctx, run, schedule.OutcomeFailed, schedule.ReasonAgentNotStarted)
	}

	return nil
}

// ending records what a run left (its branch, its guest's claim, and its pull request,
// GitHub's word) and carries out its end policy, then ends it.
func (c *Controller) ending(ctx context.Context, run schedule.Run) error {
	s, err := c.alloc.Schedule(ctx, run.ScheduleID)
	if err != nil {
		return err
	}

	ws, err := c.alloc.Workspace(ctx, run.WorkspaceID)
	if err != nil && !errors.Is(err, alloc.ErrWorkspaceNotFound) {
		return err
	}

	running := err == nil && ws.State == workspace.StateRunning

	var (
		branch string
		pr     PullRequest
	)

	if running {
		if b, ok := c.branches.Branch(ctx, ws); ok && b != "" {
			branch = b
			pr = c.prs.Find(ctx, s.Repository, s.RepositoryID, b)
		}
	}

	removal := schedule.Removal("")
	if running && run.End == schedule.EndDestroy {
		if err := c.removals.Remove(ctx, ws.ID, "schedule:"+s.ID, true); err != nil {
			c.log.Warn("a scheduled run's workspace's removal was not asked", "run", run.ID, "error", err)
		} else {
			removal = schedule.RemovalRequested
		}
	}

	now := c.now()

	_, err = c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
		r.State, r.Branch, r.BranchPushed, r.PRNumber, r.PRURL = schedule.RunEnded, branch, pr.Pushed, pr.Number, pr.URL
		r.EndedAt, r.Removal = now, removal

		if running && r.End == schedule.EndKeepHours {
			r.RemoveAfter = now.Add(time.Duration(r.KeepHours) * time.Hour)
		}

		return nil
	})

	return err
}

// carryRemovals asks every kept workspace's removal once its hours have passed, and records what
// became of every removal asked.
func (c *Controller) carryRemovals(ctx context.Context) error {
	due, err := c.alloc.DueScheduleRemovals(ctx, c.now())
	if err != nil {
		return fmt.Errorf("schedulectl: read the due removals: %w", err)
	}

	for i := range due {
		run := due[i]

		ws, err := c.alloc.Workspace(ctx, run.WorkspaceID)
		if err != nil && !errors.Is(err, alloc.ErrWorkspaceNotFound) {
			c.log.Warn("a kept workspace could not be read", "run", run.ID, "error", err)

			continue
		}

		removal := schedule.RemovalUnread
		if err == nil && ws.State == workspace.StateRunning {
			if err := c.removals.Remove(ctx, ws.ID, "schedule:"+run.ScheduleID, true); err != nil {
				c.log.Warn("a kept workspace's removal was not asked", "run", run.ID, "error", err)

				continue
			}

			removal = schedule.RemovalRequested
		}

		if _, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
			r.Removal = removal

			return nil
		}); err != nil && !errors.Is(err, alloc.ErrFenced) {
			c.log.Warn("a kept workspace's removal was not recorded", "run", run.ID, "error", err)
		}
	}

	asked, err := c.alloc.AskedScheduleRemovals(ctx)
	if err != nil {
		return fmt.Errorf("schedulectl: read the removals asked: %w", err)
	}

	for i := range asked {
		c.observeRemoval(ctx, asked[i])
	}

	return nil
}

// observeRemoval records a removal's end once the ledger proves it: the workspace destroyed,
// or its guarded removal refused, with why.
func (c *Controller) observeRemoval(ctx context.Context, run schedule.Run) {
	ws, err := c.alloc.Workspace(ctx, run.WorkspaceID)

	var (
		removal schedule.Removal
		detail  string
	)

	switch {
	case errors.Is(err, alloc.ErrWorkspaceNotFound), err == nil && ws.State == workspace.StateDestroyed:
		removal = schedule.RemovalRemoved
	case err != nil:
		return
	case ws.RemovalRefusal != "":
		removal, detail = schedule.RemovalRefused, string(ws.RemovalRefusal)
	default:
		return
	}

	if _, err := c.alloc.MoveRun(ctx, run.ID, run.Epoch, func(r *schedule.Run) error {
		r.Removal, r.RemovalDetail = removal, detail

		return nil
	}); err != nil && !errors.Is(err, alloc.ErrFenced) {
		c.log.Warn("a scheduled run's removal was not recorded", "run", run.ID, "error", err)
	}
}

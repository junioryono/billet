package app

import (
	"context"
	"log/slog"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/schedulectl"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// newScheduleController is the controller's schedule controller (#1321), over the ledger,
// the workspace controller's requests (which prove a run's owner and ask its workspace's
// removal), the node plane's relay (which reads a run's agent and checkout from its guest)
// and the workspaces Apps (which read its branch's pull request from GitHub).
func newScheduleController(cfg *config.Config, a *alloc.Allocator, plane *nodeplane.Plane,
	requests *workspacectl.Requests, steering ...schedulectl.Option,
) (*schedulectl.Controller, error) {
	block := cfg.Server.Workspaces

	return schedulectl.New(schedulectl.Deps{
		Alloc: a, Proofs: requests, Removals: requests,
		Agents:       scheduleAgents{read: newAgentReader(a, plane).read},
		Branches:     scheduleBranches{read: (&checkoutReader{computes: a, plane: plane}).read},
		PullRequests: schedulePulls{access: NewWorkspaceAccess(cfg)},
		Settings:     block.ScheduleSettings(),
		Homes:        block.Homes != nil,
		Log:          slog.Default(),
	}, steering...)
}

// scheduleAgents is the edge's read of a workspace's agent, in the controller's words: only
// a read the guest answered is one, and its time is the guest's clock.
type scheduleAgents struct {
	read func(ctx context.Context, ws workspace.Workspace) apiwire.AgentState
}

func (s scheduleAgents) AgentState(ctx context.Context, ws workspace.Workspace) schedulectl.Agent {
	got := s.read(ctx, ws)
	if got.Read != apiwire.AgentRead {
		return schedulectl.Agent{}
	}

	at, err := time.Parse(time.RFC3339, got.At)
	if err != nil && got.At != "" {
		return schedulectl.Agent{}
	}

	// A FINISH LATCHED BEFORE A RESTART (#1464) IS ITS GUEST'S WORD, AS THE REST IS: one whose time
	// is not one is no read at all.
	var finishedAt time.Time

	if got.FinishedAttempt != "" {
		if finishedAt, err = time.Parse(time.RFC3339, got.FinishedAt); err != nil {
			return schedulectl.Agent{}
		}
	}

	return schedulectl.Agent{Read: true, Session: got.Session, State: got.State, Event: got.Event, At: at,
		Restarts: got.Restarts, Replaced: got.Replaced, FinishedAttempt: got.FinishedAttempt,
		FinishedAt: finishedAt, StartRequest: got.StartRequest, StartOutcome: got.StartOutcome}
}

// scheduleBranches is the edge's read of a workspace's checkout, its branch alone: the
// guest's claim.
type scheduleBranches struct {
	read func(ctx context.Context, ws workspace.Workspace) (api.Checkout, error)
}

func (s scheduleBranches) Branch(ctx context.Context, ws workspace.Workspace) (string, bool) {
	got, err := s.read(ctx, ws)
	if err != nil {
		return "", false
	}

	return got.Branch, true
}

// schedulePullsBound bounds one run's read of its branch at GitHub.
const schedulePullsBound = 15 * time.Second

// schedulePulls asks GitHub, through the repository's workspaces App, about a run's branch:
// anything but its definite answer is unknown.
type schedulePulls struct {
	access *WorkspaceAccess
}

func (s schedulePulls) Find(ctx context.Context, repository string, repositoryID int64, branch string,
) schedulectl.PullRequest {
	ctx, cancel := context.WithTimeout(ctx, schedulePullsBound)
	defer cancel()

	got, err := s.access.BranchState(ctx, repository, repositoryID, branch)
	if err != nil {
		return schedulectl.PullRequest{Pushed: schedule.Unknown}
	}

	if !got.Pushed {
		return schedulectl.PullRequest{Pushed: schedule.NotPushed}
	}

	return schedulectl.PullRequest{Pushed: schedule.Pushed, Number: got.PRNumber, URL: got.PRURL}
}

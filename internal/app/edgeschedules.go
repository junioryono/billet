package app

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/workspacectl"
)

// edgeSchedules is the API's schedules (#1321), over the ledger and the workspaces Apps that
// prove an owner: a schedule is recorded only once GitHub says its owner may write to its
// repository, by the ids the signed-in person's own.
type edgeSchedules struct {
	a        *alloc.Allocator
	req      *workspacectl.Requests
	settings config.ScheduleSettings
	homes    bool
}

var _ api.Schedules = (*edgeSchedules)(nil)

// newEdgeSchedules is the schedules a control plane running workspaces serves, proving an
// owner through the edge's own workspace requests; nil where it runs none, which the API
// answers as not offered.
func newEdgeSchedules(cfg *config.Config, a *alloc.Allocator, req *workspacectl.Requests) *edgeSchedules {
	if cfg.Server == nil || cfg.Server.Workspaces == nil || req == nil {
		return nil
	}

	return &edgeSchedules{a: a, req: req, settings: cfg.Server.Workspaces.ScheduleSettings(),
		homes: cfg.Server.Workspaces.Homes != nil}
}

// The refusals a schedule's proof answers with, in billet's words.
var (
	refuseScheduleWriter = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
		Message: "GitHub says you may not write to that repository, so no schedule of it is yours"}
	refuseScheduleNotYou = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
		Message: "GitHub names another person by your login now; sign in again"}
	refuseScheduleUnproved = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "GitHub did not say whether you may write to that repository; try again"}
	refuseScheduleNoProof = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "no workspaces App of this deployment can prove who may write to a repository, so it keeps no " +
			"schedule"}
)

func (e *edgeSchedules) quotas() schedule.Quotas {
	return schedule.Quotas{Schedules: e.settings.MaxPerOwner, ConcurrentRuns: e.settings.ConcurrentRuns,
		RunsPerDay: e.settings.RunsPerDay}
}

// Create proves owner may write to the repository, by GitHub's ids, and records the schedule.
func (e *edgeSchedules) Create(ctx context.Context, owner api.WorkspaceOwner, req api.ScheduleCreate) (
	schedule.Schedule, error,
) {
	organisation, _, _ := config.SplitRepository(req.Repository)

	proved, err := e.req.ProveNewOwner(ctx, owner.Login, organisation, req.Repository)

	switch {
	case errors.Is(err, workspacectl.ErrRefusedByGitHub):
		return schedule.Schedule{}, refuseScheduleWriter
	case errors.Is(err, workspacectl.ErrNoWriteProof), errors.Is(err, workspacectl.ErrNotConfigured):
		return schedule.Schedule{}, refuseScheduleNoProof
	case err != nil:
		return schedule.Schedule{}, refuseScheduleUnproved
	case proved.User != owner.ID:
		return schedule.Schedule{}, refuseScheduleNotYou
	}

	return e.a.CreateSchedule(ctx, alloc.ScheduleRequest{
		Owner: owner.Login, Organisation: organisation, OwnerID: proved.User, OrganisationID: proved.Organisation,
		Repository: req.Repository, RepositoryID: proved.Repository, Name: req.Name, Ref: req.Ref,
		GoldenID: req.GoldenID, Prompt: req.Prompt, Agent: req.Agent, PermissionMode: req.PermissionMode,
		TimeLimit: req.TimeLimit, End: req.End, KeepHours: req.KeepHours, Rule: req.Rule,
		Timezone: e.settings.Timezone, CreatedBy: strings.ToLower(owner.Login),
	}, e.quotas())
}

func (e *edgeSchedules) Schedule(ctx context.Context, id string) (schedule.Schedule, error) {
	return e.a.Schedule(ctx, id)
}

// schedulesListed bounds an owner's schedules listed, deleted ones among them.
const schedulesListed = 500

func (e *edgeSchedules) SchedulesOf(ctx context.Context, ownerID int64, includeDeleted bool) ([]schedule.Schedule,
	error,
) {
	return e.a.SchedulesOf(ctx, ownerID, includeDeleted, schedulesListed)
}

func (e *edgeSchedules) Edit(ctx context.Context, id string, epoch int64,
	edit func(*schedule.Schedule) error,
) (schedule.Schedule, error) {
	// A RULE WRITTEN AGAIN IS READ IN THE DEPLOYMENT'S TIMEZONE NOW, which an operator may have
	// changed since the schedule was made.
	return e.a.EditSchedule(ctx, id, epoch, func(s *schedule.Schedule) error {
		before := s.Rule
		if err := edit(s); err != nil {
			return err
		}

		if s.Rule != before {
			s.Timezone = e.settings.Timezone
		}

		return nil
	})
}

// RunNow fires the schedule now, judged as the controller judges a slot.
func (e *edgeSchedules) RunNow(ctx context.Context, id string, guard func(schedule.Schedule) error) (schedule.Run,
	error,
) {
	return e.a.RunNow(ctx, id, alloc.Firing{Grace: e.settings.Grace, Quotas: e.quotas(), Homes: e.homes,
		Guard: guard})
}

func (e *edgeSchedules) Runs(ctx context.Context, scheduleID string, limit int) ([]schedule.Run, error) {
	return e.a.ScheduleRuns(ctx, scheduleID, limit)
}

func (e *edgeSchedules) Run(ctx context.Context, id string) (schedule.Run, error) {
	return e.a.ScheduleRun(ctx, id)
}

func (e *edgeSchedules) Timezone() string { return e.settings.Timezone }

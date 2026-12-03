package app

import (
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
)

// A RULE WRITTEN AGAIN IS READ IN THE DEPLOYMENT'S TIMEZONE NOW (#1321): an edit of its rule
// records the zone server.workspaces.schedules names now, and an edit that leaves the rule
// keeps the zone it was written in.
func TestAnEditedRuleIsReadInTheDeploymentsTimezoneNow(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	db, err := state.Open(ctx, ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 32 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	s, err := a.CreateSchedule(ctx, alloc.ScheduleRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, Repository: "acme/test",
		RepositoryID: 7777, Name: "nightly", Prompt: "Fix the flaky test.", Agent: schedule.AgentClaudeCode,
		PermissionMode: schedule.PermissionDefault, TimeLimit: time.Hour, End: schedule.EndDestroy,
		Rule:     schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays, At: 9 * 60},
		Timezone: "UTC", CreatedBy: "octocat",
	}, schedule.Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 24})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	e := &edgeSchedules{a: a, settings: config.ScheduleSettings{Timezone: "Europe/London"}}

	kept, err := e.Edit(ctx, s.ID, s.Epoch, func(s *schedule.Schedule) error {
		s.Prompt = "Fix every flaky test."

		return nil
	})
	if err != nil || kept.Timezone != "UTC" {
		t.Fatalf("an edit of the prompt alone left the zone %q (%v), want the one it was written in", kept.Timezone,
			err)
	}

	moved, err := e.Edit(ctx, s.ID, kept.Epoch, func(s *schedule.Schedule) error {
		s.Rule.At = 10 * 60

		return nil
	})
	if err != nil || moved.Timezone != "Europe/London" {
		t.Errorf("an edit of the rule recorded the zone %q (%v), want the deployment's now", moved.Timezone, err)
	}
}

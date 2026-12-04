package mcp

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/schedule"
)

// The schedules the tools reach: one of 1001's in bypassPermissions, another of theirs in
// acceptEdits.
var (
	bypassed = strings.Repeat("b", 32)
	accepted = strings.Repeat("c", 32)
)

// schedulesBackend is the API's schedules as the tools reach them, counting what was
// changed and fired.
type schedulesBackend struct {
	mu    sync.Mutex
	rows  map[string]schedule.Schedule
	edits int
	fired int
}

func newSchedulesBackend() *schedulesBackend {
	now := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	row := func(id string, mode schedule.PermissionMode) schedule.Schedule {
		return schedule.Schedule{ID: id, Owner: "p1001", OwnerID: 1001, Organisation: "acme", Repository: "acme/web",
			Name: "s" + id[:1], Prompt: "Fix it.", Agent: schedule.AgentClaudeCode, PermissionMode: mode,
			TimeLimit: time.Hour, End: schedule.EndDestroy, Timezone: "UTC", CreatedAt: now, NextSlot: now,
			Rule: schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays, At: 9 * 60}}
	}

	return &schedulesBackend{rows: map[string]schedule.Schedule{
		bypassed: row(bypassed, schedule.PermissionBypass), accepted: row(accepted, schedule.PermissionAcceptEdits),
	}}
}

func (b *schedulesBackend) Create(context.Context, api.WorkspaceOwner, api.ScheduleCreate) (schedule.Schedule,
	error,
) {
	return schedule.Schedule{}, alloc.ErrScheduleRefused
}

func (b *schedulesBackend) Schedule(_ context.Context, id string) (schedule.Schedule, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	s, ok := b.rows[id]
	if !ok {
		return schedule.Schedule{}, alloc.ErrScheduleNotFound
	}

	return s, nil
}

func (b *schedulesBackend) SchedulesOf(context.Context, int64, bool) ([]schedule.Schedule, error) {
	return nil, nil
}

func (b *schedulesBackend) Edit(_ context.Context, id string, _ int64, edit func(*schedule.Schedule) error) (
	schedule.Schedule, error,
) {
	b.mu.Lock()
	defer b.mu.Unlock()

	s := b.rows[id]
	if err := edit(&s); err != nil {
		return schedule.Schedule{}, err
	}

	b.rows[id], b.edits = s, b.edits+1

	return s, nil
}

func (b *schedulesBackend) RunNow(_ context.Context, id string, guard func(schedule.Schedule) error) (schedule.Run,
	error,
) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if guard != nil {
		if err := guard(b.rows[id]); err != nil {
			return schedule.Run{}, err
		}
	}

	b.fired++

	return schedule.Run{ID: strings.Repeat("d", 32), ScheduleID: id, Manual: true, State: schedule.RunFiring}, nil
}

func (b *schedulesBackend) Runs(context.Context, string, int) ([]schedule.Run, error) {
	return nil, nil
}

func (b *schedulesBackend) Run(context.Context, string) (schedule.Run, error) {
	return schedule.Run{}, alloc.ErrScheduleRunNotFound
}

func (b *schedulesBackend) Timezone() string { return "UTC" }

// WHAT A bypassPermissions SCHEDULE ASKS IS SET ONLY BY ITS OWNER'S OWN HAND (#1321): through
// MCP it is never changed but to pause it or move it to another mode, and never fired; a
// schedule in another mode is changed and fired as asked.
func TestMCPNeverChangesOrFiresABypassSchedule(t *testing.T) {
	t.Parallel()

	b := newSchedulesBackend()
	srv := edge(t, Handler(api.NewWorkspaceOps(newBackend()), api.NewScheduleOps(b, time.Now), "test"),
		grants{"me": token(t, "1001")})
	cs := session(t, srv, "me", "", nil)

	for name, c := range map[string]struct {
		tool    string
		args    map[string]any
		refused bool
	}{
		"a bypass schedule's prompt": {"update_schedule", map[string]any{"id": bypassed,
			"edit": map[string]any{"prompt": "Do something else."}}, true},
		"a bypass schedule resumed": {"update_schedule", map[string]any{"id": bypassed,
			"edit": map[string]any{"paused": false}}, true},
		"a bypass schedule fired": {"run_schedule_now", map[string]any{"id": bypassed}, true},
		"a bypass schedule paused": {"update_schedule", map[string]any{"id": bypassed,
			"edit": map[string]any{"paused": true}}, false},
		"a bypass schedule moved to acceptEdits": {"update_schedule", map[string]any{"id": bypassed,
			"edit": map[string]any{"permission_mode": "acceptEdits"}}, false},
		"another mode's prompt": {"update_schedule", map[string]any{"id": accepted,
			"edit": map[string]any{"prompt": "Do something else."}}, false},
		"another mode fired": {"run_schedule_now", map[string]any{"id": accepted}, false},
	} {
		b.mu.Lock()
		before := b.edits + b.fired
		b.rows[bypassed] = newSchedulesBackend().rows[bypassed]
		b.mu.Unlock()

		res := call(t, cs, c.tool, c.args)

		b.mu.Lock()
		acted := b.edits+b.fired != before
		b.mu.Unlock()

		if refused := strings.Contains(textOf(res), "never through MCP"); refused != c.refused || acted == c.refused {
			t.Errorf("%s: %s answered %q (error %t), acted %t; want refused %t", name, c.tool, textOf(res),
				res.IsError, acted, c.refused)
		}
	}
}

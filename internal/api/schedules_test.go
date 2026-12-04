package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/schedule"
)

// fakeSchedules is the schedules backend, in memory: octocat (1001) holds one, hubot (2002)
// another.
type fakeSchedules struct {
	mu      sync.Mutex
	rows    map[string]schedule.Schedule
	runs    map[string]schedule.Run
	created []api.ScheduleCreate
	full    bool
}

func scheduleID(n int) string { return strings.Repeat("a", 31) + string(rune('0'+n)) }

func newFakeSchedules() *fakeSchedules {
	rule := schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.Weekdays, At: 9 * 60}

	return &fakeSchedules{
		rows: map[string]schedule.Schedule{
			scheduleID(1): {ID: scheduleID(1), OwnerID: 1001, Owner: "octocat", Repository: "acme/api",
				Name: "nightly", Prompt: "Fix it.", Agent: schedule.AgentClaudeCode,
				PermissionMode: schedule.PermissionDefault, TimeLimit: time.Hour, End: schedule.EndDestroy, Rule: rule,
				Timezone: "UTC", NextSlot: now.Add(14 * time.Hour), CreatedAt: now, UpdatedAt: now},
			scheduleID(2): {ID: scheduleID(2), OwnerID: 2002, Owner: "hubot", Repository: "acme/api",
				Name: "theirs", Prompt: "Theirs.", Agent: schedule.AgentClaudeCode,
				PermissionMode: schedule.PermissionBypass, TimeLimit: time.Hour, End: schedule.EndKeep, Rule: rule,
				Timezone: "UTC", CreatedAt: now, UpdatedAt: now},
		},
		runs: map[string]schedule.Run{
			scheduleID(5): {ID: scheduleID(5), ScheduleID: scheduleID(1), State: schedule.RunEnded,
				Outcome: schedule.OutcomeFinished, WorkspaceName: "nightly-20261203-0900", PRNumber: 42,
				Slot: now, CreatedAt: now},
			// ANOTHER'S SCHEDULE'S RUN, which the fake's Runs lists beside the owner's, as a
			// backend that ignored the schedule asked would.
			scheduleID(7): {ID: scheduleID(7), ScheduleID: scheduleID(2), State: schedule.RunEnded,
				Outcome: schedule.OutcomeFinished, WorkspaceName: "theirs-20261203-0900", Slot: now, CreatedAt: now},
		},
	}
}

func (f *fakeSchedules) Create(_ context.Context, owner api.WorkspaceOwner, req api.ScheduleCreate) (
	schedule.Schedule, error,
) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.full {
		return schedule.Schedule{}, &schedule.Exceeded{Which: schedule.QuotaSchedules, Limit: 10}
	}

	f.created = append(f.created, req)
	s := schedule.Schedule{ID: scheduleID(3), OwnerID: owner.ID, Owner: owner.Login, Repository: req.Repository,
		Name: req.Name, Prompt: req.Prompt, Agent: req.Agent, PermissionMode: req.PermissionMode,
		TimeLimit: req.TimeLimit, End: req.End, Rule: req.Rule, Timezone: "UTC", NextSlot: now.Add(time.Hour),
		CreatedAt: now, UpdatedAt: now}
	f.rows[s.ID] = s

	return s, nil
}

func (f *fakeSchedules) Schedule(_ context.Context, id string) (schedule.Schedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	s, ok := f.rows[id]
	if !ok {
		return schedule.Schedule{}, alloc.ErrScheduleNotFound
	}

	return s, nil
}

func (f *fakeSchedules) SchedulesOf(context.Context, int64, bool) ([]schedule.Schedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]schedule.Schedule, 0, len(f.rows))
	for id := range f.rows {
		out = append(out, f.rows[id])
	}

	return out, nil
}

func (f *fakeSchedules) Edit(_ context.Context, id string, _ int64, edit func(*schedule.Schedule) error) (
	schedule.Schedule, error,
) {
	f.mu.Lock()
	defer f.mu.Unlock()

	s := f.rows[id]
	if err := edit(&s); err != nil {
		return schedule.Schedule{}, err
	}

	f.rows[id] = s

	return s, nil
}

func (f *fakeSchedules) RunNow(_ context.Context, id string, guard func(schedule.Schedule) error) (schedule.Run,
	error,
) {
	if guard != nil {
		f.mu.Lock()
		s := f.rows[id]
		f.mu.Unlock()

		if err := guard(s); err != nil {
			return schedule.Run{}, err
		}
	}

	return schedule.Run{ID: scheduleID(6), ScheduleID: id, Manual: true, State: schedule.RunFiring, Slot: now,
		CreatedAt: now}, nil
}

func (f *fakeSchedules) Runs(_ context.Context, scheduleID string, _ int) ([]schedule.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []schedule.Run

	for id := range f.runs {
		out = append(out, f.runs[id])
	}

	return out, nil
}

func (f *fakeSchedules) Run(_ context.Context, id string) (schedule.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	r, ok := f.runs[id]
	if !ok {
		return schedule.Run{}, alloc.ErrScheduleRunNotFound
	}

	return r, nil
}

func (f *fakeSchedules) Timezone() string { return "UTC" }

func schedulesAPI(t *testing.T, s api.Schedules) *api.API {
	t.Helper()

	a, err := api.New(&fakeJobs{}, backend(), nil, nil, func() time.Time { return now }, api.WithSchedules(s))
	if err != nil {
		t.Fatal(err)
	}

	return a
}

// A SCHEDULE IS ITS OWNER'S (#1321): the caller lists and reads their own, with its next run
// in the editor's words and the default mode's note; another's, read, changed or fired, is a
// schedule that does not exist, as is a run of another's.
func TestAScheduleIsItsOwners(t *testing.T) {
	t.Parallel()

	f := newFakeSchedules()
	a := schedulesAPI(t, f)
	g := person(t, "")

	code, body := send(t, a, g, http.MethodGet, "/api/v1/schedules", "/api/v1/schedules", "")

	var list api.ScheduleList
	if err := json.Unmarshal(body, &list); err != nil || code != http.StatusOK || len(list.Schedules) != 1 ||
		list.Schedules[0].Name != "nightly" || list.Schedules[0].NextRunIn != "in 14 hours" ||
		list.Schedules[0].PermissionNote == "" || list.Schedules[0].Description != "Every 1 day on weekdays at 9:00 AM" {
		t.Fatalf("the list answered %d %s", code, body)
	}

	for name, c := range map[string]struct{ method, pattern, target, body string }{
		"read":    {http.MethodGet, "/api/v1/schedules/{id}", "/api/v1/schedules/" + scheduleID(2), ""},
		"changed": {http.MethodPatch, "/api/v1/schedules/{id}", "/api/v1/schedules/" + scheduleID(2), `{"paused":true}`},
		"deleted": {http.MethodDelete, "/api/v1/schedules/{id}", "/api/v1/schedules/" + scheduleID(2), ""},
		"fired":   {http.MethodPost, "/api/v1/schedules/{id}/run", "/api/v1/schedules/" + scheduleID(2) + "/run", ""},
		"its runs": {http.MethodGet, "/api/v1/schedules/{id}/runs",
			"/api/v1/schedules/" + scheduleID(2) + "/runs", ""},
		"a run of another schedule": {http.MethodGet, "/api/v1/schedules/{id}/runs/{run}",
			"/api/v1/schedules/" + scheduleID(1) + "/runs/" + scheduleID(7), ""},
	} {
		if code, body := send(t, a, g, c.method, c.pattern, c.target, c.body); code != http.StatusNotFound {
			t.Errorf("another's schedule %s answered %d %s, want 404", name, code, body)
		}
	}

	if f.rows[scheduleID(2)].Paused() || f.rows[scheduleID(2)].Deleted() {
		t.Error("another's schedule was changed")
	}
}

// A SCHEDULE IS RECORDED ONLY AS ITS RULES ALLOW, refused before the backend is asked, and an
// owner's quota answers 429 naming it.
func TestAScheduleIsRecordedOnlyAsItsRulesAllow(t *testing.T) {
	t.Parallel()

	good := `{"name":"nightly-2","repository":"acme/api","prompt":"Fix it.","permission_mode":"acceptEdits",` +
		`"rule":{"interval":2,"unit":"week","days":["monday","friday"],"at":"09:30"}}`

	f := newFakeSchedules()
	a := schedulesAPI(t, f)
	g := person(t, "")

	code, body := send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules", good)
	if code != http.StatusCreated || len(f.created) != 1 ||
		f.created[0].Rule != (schedule.Rule{Interval: 2, Unit: schedule.UnitWeek,
			Days: schedule.Monday | schedule.Friday, At: 570}) || f.created[0].TimeLimit != time.Hour ||
		f.created[0].End != schedule.EndDestroy {
		t.Fatalf("a good schedule answered %d %s, asked %+v", code, body, f.created)
	}

	for name, bad := range map[string]string{
		"a rule every 13":      strings.Replace(good, `"interval":2`, `"interval":13`, 1),
		"a quarter past":       strings.Replace(good, `"09:30"`, `"09:15"`, 1),
		"a day that is none":   strings.Replace(good, `"friday"`, `"funday"`, 1),
		"a blank prompt":       strings.Replace(good, `"Fix it."`, `"  "`, 1),
		"an agent that is not": strings.Replace(good, `"prompt"`, `"agent":"codex","prompt"`, 1),
		"a mode that is not":   strings.Replace(good, `"acceptEdits"`, `"plan"`, 1),
		"a name with capitals": strings.Replace(good, `"nightly-2"`, `"Nightly"`, 1),
		"a ref git refuses":    strings.Replace(good, `"prompt"`, `"ref":"a..b","prompt"`, 1),
		"an unknown member":    strings.Replace(good, `"prompt"`, `"cron":"* * * * *","prompt"`, 1),
	} {
		if code, body := send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules", bad); code !=
			http.StatusBadRequest {
			t.Errorf("%s answered %d %s, want 400", name, code, body)
		}
	}

	if len(f.created) != 1 {
		t.Errorf("a refused schedule reached the backend: %+v", f.created)
	}

	f.full = true

	code, body = send(t, a, g, http.MethodPost, "/api/v1/schedules", "/api/v1/schedules", good)

	var refused api.ErrorResponse
	if err := json.Unmarshal(body, &refused); err != nil || code != http.StatusTooManyRequests ||
		refused.Error.Quota != schedule.QuotaSchedules {
		t.Errorf("a schedule past its owner's quota answered %d %s, want 429 naming the schedules quota", code, body)
	}
}

// A SCHEDULE'S OWNER PAUSES IT, FIRES IT NOW AND READS ITS RUNS: each run with its session's
// title, where claude.ai/code lists it.
func TestAnOwnerPausesFiresAndReadsTheirSchedule(t *testing.T) {
	t.Parallel()

	f := newFakeSchedules()
	a := schedulesAPI(t, f)
	g := person(t, "")
	mine := "/api/v1/schedules/" + scheduleID(1)

	code, body := send(t, a, g, http.MethodPatch, "/api/v1/schedules/{id}", mine, `{"paused":true}`)

	var paused api.ScheduleResponse
	if err := json.Unmarshal(body, &paused); err != nil || code != http.StatusOK || !paused.Paused ||
		paused.NextRunAt != "" {
		t.Errorf("pausing answered %d %s, want paused with no next run", code, body)
	}

	if code, body := send(t, a, g, http.MethodPost, "/api/v1/schedules/{id}/run", mine+"/run", ""); code !=
		http.StatusAccepted {
		t.Errorf("firing it now answered %d %s", code, body)
	}

	code, body = send(t, a, g, http.MethodGet, "/api/v1/schedules/{id}/runs", mine+"/runs", "")

	var runs api.RunList
	if err := json.Unmarshal(body, &runs); err != nil || code != http.StatusOK || len(runs.Runs) != 1 ||
		runs.Runs[0].SessionTitle != "nightly-20261203-0900" || runs.Runs[0].SessionURL != "https://claude.ai/code" ||
		runs.Runs[0].PRNumber != 42 {
		t.Errorf("its runs answered %d %s", code, body)
	}

	if code, body := send(t, a, g, http.MethodGet, "/api/v1/schedules/{id}/runs/{run}",
		mine+"/runs/"+scheduleID(5), ""); code != http.StatusOK {
		t.Errorf("one of its runs answered %d %s", code, body)
	}
}

// AN EDGE THAT OFFERS NO SCHEDULES SAYS SO, to everyone alike.
func TestAnEdgeWithoutSchedulesSaysSo(t *testing.T) {
	t.Parallel()

	if code, body := send(t, workspacesAPI(t, backend()), person(t, ""), http.MethodGet, "/api/v1/schedules",
		"/api/v1/schedules", ""); code != http.StatusNotImplemented {
		t.Errorf("an edge without schedules answered %d %s, want 501", code, body)
	}
}

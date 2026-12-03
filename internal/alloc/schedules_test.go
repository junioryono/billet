package alloc

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/workspace"
)

// scheduleClock is the allocator's clock, moved by a test.
type scheduleClock struct{ at atomic.Pointer[time.Time] }

func (c *scheduleClock) set(t time.Time) { c.at.Store(&t) }
func (c *scheduleClock) now() time.Time  { return *c.at.Load() }

// scheduled is an allocator with a published golden, its clock at 08:00 UTC on 2026-12-03,
// and a schedule of the octocat's that runs every day at 09:00 UTC.
func scheduled(t *testing.T) (*Allocator, *scheduleClock, workspace.Golden, schedule.Schedule) {
	t.Helper()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)

	clock := &scheduleClock{}
	clock.set(time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC))
	a.now = clock.now

	s, err := a.CreateSchedule(t.Context(), scheduleRequest("nightly"), quotas())
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	return a, clock, g, s
}

func scheduleRequest(name string) ScheduleRequest {
	return ScheduleRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, Repository: "acme/test",
		RepositoryID: 7777, Name: name, Prompt: "Fix the flaky test.", Agent: schedule.AgentClaudeCode,
		PermissionMode: schedule.PermissionAcceptEdits, TimeLimit: time.Hour, End: schedule.EndDestroy,
		Rule:     schedule.Rule{Interval: 1, Unit: schedule.UnitDay, Days: schedule.AllDays, At: 9 * 60},
		Timezone: "UTC", CreatedBy: "octocat",
	}
}

func quotas() schedule.Quotas {
	return schedule.Quotas{Schedules: 3, ConcurrentRuns: 2, RunsPerDay: 24}
}

// homed is a firing whose owner's home a workspace proved mounted.
func homed(t *testing.T, a *Allocator, g workspace.Golden) Firing {
	t.Helper()

	ws, _, err := a.CreateWorkspace(t.Context(), CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: "signed-in", GoldenID: g.ID, CreatedBy: "test",
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}

	if err := a.SetConversationHome(t.Context(), ws.ID, "cephfs"); err != nil {
		t.Fatalf("SetConversationHome: %v", err)
	}

	return Firing{Grace: 15 * time.Minute, Quotas: quotas(), Homes: true}
}

func runsOf(t *testing.T, a *Allocator, s schedule.Schedule) []schedule.Run {
	t.Helper()

	runs, err := a.ScheduleRuns(t.Context(), s.ID, 100)
	if err != nil {
		t.Fatalf("ScheduleRuns: %v", err)
	}

	return runs
}

// A SLOT FIRES ONCE HOWEVER OFTEN IT IS ASKED: sixteen firings of one due slot at once record
// one run, and the schedule moves to its next slot in the same transaction.
func TestASlotFiresOnceHoweverOftenItIsAsked(t *testing.T) {
	t.Parallel()

	a, clock, g, s := scheduled(t)
	f := homed(t, a, g)

	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	if !s.NextSlot.Equal(slot) {
		t.Fatalf("a schedule made at 08:00 is due at %v, want 09:00", s.NextSlot)
	}

	// NOT YET DUE: nothing fires.
	if _, fired, err := a.FireSlot(t.Context(), s.ID, f); err != nil || fired {
		t.Fatalf("a slot not yet due fired (%t, %v)", fired, err)
	}

	clock.set(slot.Add(time.Minute))

	var (
		wg    sync.WaitGroup
		fires atomic.Int32
	)

	for range 16 {
		wg.Go(func() {
			if _, fired, err := a.FireSlot(t.Context(), s.ID, f); err == nil && fired {
				fires.Add(1)
			}
		})
	}

	wg.Wait()

	runs := runsOf(t, a, s)
	if fires.Load() != 1 || len(runs) != 1 || runs[0].State != schedule.RunFiring || !runs[0].Slot.Equal(slot) ||
		!runs[0].Admitted {
		t.Fatalf("sixteen firings of one slot: %d fired, runs %+v; want one firing run of 09:00", fires.Load(), runs)
	}

	after, err := a.Schedule(t.Context(), s.ID)
	if err != nil || !after.NextSlot.Equal(slot.Add(24*time.Hour)) {
		t.Errorf("the schedule's next slot is %v (%v), want the next day's", after.NextSlot, err)
	}
}

// A SLOT PAST ITS GRACE IS MISSED, as one run for the whole stretch, and the schedule moves to
// its first slot still within the grace, which then fires.
func TestASlotPastItsGraceIsMissedAndTheScheduleMovesOn(t *testing.T) {
	t.Parallel()

	a, clock, g, s := scheduled(t)
	f := homed(t, a, g)

	// TWO DAYS LATER, A MINUTE PAST THAT DAY'S SLOT: two slots missed, the third still in grace.
	clock.set(time.Date(2026, 12, 5, 9, 1, 0, 0, time.UTC))

	missed, fired, err := a.FireSlot(t.Context(), s.ID, f)
	if err != nil || !fired || missed.Outcome != schedule.OutcomeMissed || missed.State != schedule.RunEnded ||
		missed.Admitted || !missed.Slot.Equal(s.NextSlot) {
		t.Fatalf("a slot past its grace: %+v (%t, %v); want one missed run of the first slot", missed, fired, err)
	}

	run, fired, err := a.FireSlot(t.Context(), s.ID, f)
	if err != nil || !fired || run.State != schedule.RunFiring ||
		!run.Slot.Equal(time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("the slot within grace: %+v (%t, %v); want it firing", run, fired, err)
	}

	if runs := runsOf(t, a, s); len(runs) != 2 {
		t.Errorf("%d runs recorded, want the missed stretch and the one fired", len(runs))
	}
}

// A SLOT WHILE A RUN IS OPEN IS SKIPPED, recorded and admitted against nothing.
func TestASlotWhileARunIsOpenIsSkipped(t *testing.T) {
	t.Parallel()

	a, clock, g, s := scheduled(t)
	f := homed(t, a, g)

	clock.set(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))

	if _, _, err := a.FireSlot(t.Context(), s.ID, f); err != nil {
		t.Fatal(err)
	}

	clock.set(time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC))

	run, fired, err := a.FireSlot(t.Context(), s.ID, f)
	if err != nil || !fired || run.Outcome != schedule.OutcomeSkipped || run.Reason != schedule.ReasonOverlap ||
		run.Admitted {
		t.Errorf("a slot while a run is open: %+v (%t, %v); want skipped for overlap", run, fired, err)
	}
}

// A RUN IS REFUSED BY ITS OWNER'S QUOTAS, OR A HOME NEVER PROVED, and the refusal is recorded.
func TestARunIsRefusedByQuotasOrAHomeNeverProved(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		homes, proved bool
		quotas        schedule.Quotas
		want          schedule.Reason
	}{
		"no homes in the deployment": {false, true, quotas(), schedule.ReasonNoHome},
		"no home ever proved":        {true, false, quotas(), schedule.ReasonNoHome},
		"the day's quota":            {true, true, schedule.Quotas{Schedules: 3, ConcurrentRuns: 2}, schedule.ReasonRunsPerDay},
		"admitted":                   {true, true, quotas(), ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, clock, g, s := scheduled(t)

			f := Firing{Grace: 15 * time.Minute, Quotas: c.quotas, Homes: c.homes}
			if c.proved {
				homed(t, a, g)
			}

			clock.set(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))

			run, _, err := a.FireSlot(t.Context(), s.ID, f)
			if err != nil {
				t.Fatal(err)
			}

			if c.want == "" {
				if run.State != schedule.RunFiring {
					t.Errorf("an admissible run is %+v, want firing", run)
				}

				return
			}

			if run.Outcome != schedule.OutcomeRefused || run.Reason != c.want || run.Admitted ||
				run.State != schedule.RunEnded {
				t.Errorf("a refused run is %+v, want refused for %s", run, c.want)
			}
		})
	}
}

// THE CONCURRENCY QUOTA COUNTS EVERY SCHEDULE OF THE OWNER'S.
func TestTheConcurrencyQuotaCountsEveryScheduleOfTheOwners(t *testing.T) {
	t.Parallel()

	a, clock, g, s := scheduled(t)
	f := homed(t, a, g)
	f.Quotas.ConcurrentRuns = 1

	other, err := a.CreateSchedule(t.Context(), scheduleRequest("weekly"), quotas())
	if err != nil {
		t.Fatal(err)
	}

	clock.set(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))

	if run, _, err := a.FireSlot(t.Context(), s.ID, f); err != nil || run.State != schedule.RunFiring {
		t.Fatalf("the first schedule's run: %+v, %v", run, err)
	}

	run, _, err := a.FireSlot(t.Context(), other.ID, f)
	if err != nil || run.Reason != schedule.ReasonConcurrentRuns {
		t.Errorf("a second schedule's run past the concurrency quota: %+v, %v", run, err)
	}
}

// A PAUSED SCHEDULE FIRES NOTHING, AND A RESUMED ONE FIRES FROM NOW, never each slot it was
// paused across.
func TestAPausedScheduleFiresNothingAndResumesFromNow(t *testing.T) {
	t.Parallel()

	a, clock, g, s := scheduled(t)
	f := homed(t, a, g)

	paused, err := a.EditSchedule(t.Context(), s.ID, s.Epoch, func(s *schedule.Schedule) error {
		s.PausedAt = clock.now()

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	clock.set(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))

	if _, fired, err := a.FireSlot(t.Context(), s.ID, f); err != nil || fired {
		t.Fatalf("a paused schedule fired (%t, %v)", fired, err)
	}

	resumed, err := a.EditSchedule(t.Context(), s.ID, paused.Epoch, func(s *schedule.Schedule) error {
		s.PausedAt = time.Time{}

		return nil
	})
	if err != nil || !resumed.NextSlot.Equal(time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("a resumed schedule is due at %v (%v), want the next slot from now", resumed.NextSlot, err)
	}

	if runs := runsOf(t, a, s); len(runs) != 0 {
		t.Errorf("a pause recorded %d runs, want none", len(runs))
	}
}

// A RUN STARTS ONE WORKSPACE, NAMED FOR ITS SLOT, past a name already held, with its task; a
// second start of it, fenced, makes none.
func TestARunStartsOneWorkspaceNamedForItsSlot(t *testing.T) {
	t.Parallel()

	a, clock, g, s := scheduled(t)
	f := homed(t, a, g)

	// THE SLOT'S FIRST NAME ALREADY HELD by an open workspace of the owner's.
	if _, _, err := a.CreateWorkspace(t.Context(), CreateRequest{
		Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
		Repository: "acme/test", Name: "nightly-20261203-0900", GoldenID: g.ID, CreatedBy: "test",
	}); err != nil {
		t.Fatal(err)
	}

	clock.set(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))

	run, _, err := a.FireSlot(t.Context(), s.ID, f)
	if err != nil {
		t.Fatal(err)
	}

	proved := ProvedOwner{User: 583231, Organisation: 9919, Repository: 7777}

	// ANOTHER'S PROOF STARTS NOTHING.
	if _, _, err := a.StartRun(t.Context(), run.ID, run.Epoch, ScheduledStart{
		Owner: ProvedOwner{User: 1, Organisation: 9919, Repository: 7777}, GoldenID: g.ID, CreatedBy: "schedule",
	}); !errors.Is(err, ErrScheduleRefused) {
		t.Errorf("a start proved for another owner answered %v, want refused", err)
	}

	started, ws, err := a.StartRun(t.Context(), run.ID, run.Epoch, ScheduledStart{Owner: proved, GoldenID: g.ID,
		CreatedBy: "schedule:" + s.ID})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	if ws.Name != "nightly-20261203-0900-2" || !started.Renamed || started.WorkspaceID != ws.ID ||
		started.State != schedule.RunStarting || started.Conversation == "" || started.Conversation != ws.Conversation {
		t.Errorf("the run started %+v as workspace %q; want starting, renamed past the held name, its conversation "+
			"recorded", started, ws.Name)
	}

	prompt, mode, found, err := a.WorkspaceTask(t.Context(), ws.ID)
	if err != nil || !found || prompt != s.Prompt || mode != schedule.PermissionAcceptEdits {
		t.Errorf("the workspace's task is %q/%s (%t, %v), want the schedule's", prompt, mode, found, err)
	}

	// THE SAME START AGAIN, AT THE EPOCH IT READ, IS FENCED AND MAKES NO WORKSPACE.
	if _, _, err := a.StartRun(t.Context(), run.ID, run.Epoch, ScheduledStart{Owner: proved, GoldenID: g.ID,
		CreatedBy: "schedule"}); !errors.Is(err, ErrFenced) {
		t.Errorf("a second start of one run answered %v, want fenced", err)
	}

	if again, err := a.ScheduleRun(t.Context(), run.ID); err != nil || again.WorkspaceID != ws.ID ||
		again.Epoch != started.Epoch {
		t.Errorf("after a second start the run is %+v (%v), want the one start's", again, err)
	}

	open, err := a.OpenWorkspaces(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	made := 0
	for i := range open {
		if strings.HasPrefix(open[i].Name, "nightly-20261203-0900") {
			made++
		}
	}

	if made != 2 {
		t.Errorf("%d workspaces bear the slot's name, want the one held before and the one start's", made)
	}
}

// A RUN MOVES FORWARD ONLY, ITS OUTCOME WRITTEN ONCE, FROM ITS CLOSED SET.
func TestARunMovesForwardOnly(t *testing.T) {
	t.Parallel()

	a, clock, g, s := scheduled(t)
	f := homed(t, a, g)
	clock.set(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))

	run, _, err := a.FireSlot(t.Context(), s.ID, f)
	if err != nil {
		t.Fatal(err)
	}

	for name, edit := range map[string]func(r *schedule.Run){
		"firing to running":     func(r *schedule.Run) { r.State = schedule.RunRunning },
		"ended with no outcome": func(r *schedule.Run) { r.State = schedule.RunEnded },
		"an unknown outcome":    func(r *schedule.Run) { r.State, r.Outcome = schedule.RunEnded, "done" },
		"another slot":          func(r *schedule.Run) { r.Slot = r.Slot.Add(time.Hour) },
	} {
		if _, err := a.MoveRun(t.Context(), run.ID, run.Epoch, func(r *schedule.Run) error {
			edit(r)

			return nil
		}); !errors.Is(err, ErrScheduleRefused) {
			t.Errorf("%s answered %v, want refused", name, err)
		}
	}

	ended, err := a.MoveRun(t.Context(), run.ID, run.Epoch, func(r *schedule.Run) error {
		r.State, r.Outcome, r.Reason = schedule.RunEnded, schedule.OutcomeFailed, schedule.ReasonNoCapacity

		return nil
	})
	if err != nil || ended.EndedAt.IsZero() {
		t.Fatalf("ending the run: %+v, %v", ended, err)
	}

	if _, err := a.MoveRun(t.Context(), run.ID, ended.Epoch, func(r *schedule.Run) error {
		r.Outcome = schedule.OutcomeFinished

		return nil
	}); !errors.Is(err, ErrScheduleRefused) {
		t.Errorf("rewriting an outcome answered %v, want refused", err)
	}

	if _, err := a.MoveRun(t.Context(), run.ID, run.Epoch, func(*schedule.Run) error { return nil }); !errors.Is(err,
		ErrFenced) {
		t.Errorf("a move at a stale epoch answered %v, want fenced", err)
	}
}

// AN OWNER'S SCHEDULES ARE HELD TO THEIR QUOTA AND A NAME EACH, and an edit keeps what names a
// schedule, anchoring it again when its rule changes.
func TestAnOwnersSchedulesAreHeldToTheirQuotaAndNames(t *testing.T) {
	t.Parallel()

	a, clock, _, s := scheduled(t)

	var e *schedule.Exceeded

	if _, err := a.CreateSchedule(t.Context(), scheduleRequest("nightly"), quotas()); !errors.Is(err,
		ErrScheduleRefused) || !strings.Contains(err.Error(), "already have a schedule named") {
		t.Errorf("a second schedule of one name answered %v", err)
	}

	for _, name := range []string{"second", "third"} {
		if _, err := a.CreateSchedule(t.Context(), scheduleRequest(name), quotas()); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := a.CreateSchedule(t.Context(), scheduleRequest("fourth"), quotas()); !errors.As(err, &e) ||
		e.Which != schedule.QuotaSchedules {
		t.Errorf("a fourth schedule past a quota of three answered %v", err)
	}

	if _, err := a.EditSchedule(t.Context(), s.ID, s.Epoch, func(s *schedule.Schedule) error {
		s.Name = "renamed"

		return nil
	}); !errors.Is(err, ErrScheduleRefused) {
		t.Errorf("renaming a schedule answered %v, want refused", err)
	}

	clock.set(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC))

	edited, err := a.EditSchedule(t.Context(), s.ID, s.Epoch, func(s *schedule.Schedule) error {
		s.Rule = schedule.Rule{Interval: 2, Unit: schedule.UnitWeek, Days: schedule.Monday, At: 9 * 60}

		return nil
	})
	if err != nil || !edited.Anchor.Equal(clock.now()) ||
		!edited.NextSlot.Equal(time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("a changed rule is anchored at %v and due %v (%v); want now and its second week's Monday",
			edited.Anchor, edited.NextSlot, err)
	}

	deleted, err := a.EditSchedule(t.Context(), s.ID, edited.Epoch, func(s *schedule.Schedule) error {
		s.DeletedAt = clock.now()

		return nil
	})
	if err != nil || !deleted.Deleted() {
		t.Fatalf("deleting: %v", err)
	}

	if _, err := a.CreateSchedule(t.Context(), scheduleRequest("nightly"), quotas()); err != nil {
		t.Errorf("a deleted schedule's name was not free again, nor its quota: %v", err)
	}
}

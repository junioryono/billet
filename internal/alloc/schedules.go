package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/workspace"
)

// The schedule errors (#1321).
var (
	// ErrScheduleNotFound is a schedule the ledger does not hold.
	ErrScheduleNotFound = errors.New("no such schedule")
	// ErrScheduleRunNotFound is a run the ledger does not hold.
	ErrScheduleRunNotFound = errors.New("no such scheduled run")
	// ErrScheduleRefused is a schedule, an edit or a run the ledger refuses, its words beside
	// it.
	ErrScheduleRefused = errors.New("schedule refused")
	// ErrOwnerCap is a workspace refused because its owner holds as many open workspaces as
	// server.workspaces allows one owner: a scheduled run refused for it names the cap.
	ErrOwnerCap = errors.New("the owner holds the most open workspaces allowed")
	// ErrScheduleStopped is a firing run whose schedule was deleted or paused since: it
	// starts nothing.
	ErrScheduleStopped = errors.New("the run's schedule was deleted or paused")
	// ErrScheduleChanged is a start whose proof was made from an earlier revision of its
	// schedule: proved again from the edit, never started from two.
	ErrScheduleChanged = errors.New("the schedule changed since its run was proved")
	// ErrStartWindowPassed is a run past the deadline it may start by.
	ErrStartWindowPassed = errors.New("the run's start window has passed")
)

// ScheduleRequest is a new schedule, its owner proved able to write to Repository by
// GitHub's ids before it is asked.
type ScheduleRequest struct {
	Owner, Organisation     string
	OwnerID, OrganisationID int64
	Repository              string
	RepositoryID            int64
	Name                    string
	Ref                     string
	GoldenID                string
	Prompt                  string
	Agent                   schedule.Agent
	PermissionMode          schedule.PermissionMode
	TimeLimit               time.Duration
	End                     schedule.EndPolicy
	KeepHours               int
	Rule                    schedule.Rule
	// Timezone is the IANA zone the rule's days and time are read in, the deployment's.
	Timezone  string
	CreatedBy string
}

// CreateSchedule records a new schedule, admitted against its owner's quota in the
// transaction that records it, anchored now and due at its rule's first slot after now.
func (a *Allocator) CreateSchedule(ctx context.Context, req ScheduleRequest, quotas schedule.Quotas) (
	schedule.Schedule, error,
) {
	now := a.now()

	s := schedule.Schedule{
		Owner: req.Owner, Organisation: req.Organisation, OwnerID: req.OwnerID,
		OrganisationID: req.OrganisationID, Repository: req.Repository, RepositoryID: req.RepositoryID,
		Name: req.Name, Ref: req.Ref, GoldenID: req.GoldenID, Prompt: req.Prompt, Agent: req.Agent,
		PermissionMode: req.PermissionMode, TimeLimit: req.TimeLimit, End: req.End, KeepHours: req.KeepHours,
		Rule: req.Rule, Anchor: now, Timezone: req.Timezone, CreatedBy: req.CreatedBy, CreatedAt: now,
		UpdatedAt: now,
	}

	if err := checkSchedule(&s); err != nil {
		return schedule.Schedule{}, fmt.Errorf("%w: %w", ErrScheduleRefused, err)
	}

	if err := nextSlotAfter(&s, now); err != nil {
		return schedule.Schedule{}, err
	}

	id, err := newLeaseID()
	if err != nil {
		return schedule.Schedule{}, err
	}

	s.ID = id

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := refuseIfSealed(ctx, tx); err != nil {
			return err
		}

		q := state.WriteQueries(tx)

		held, err := q.CountWorkspaceSchedulesOfOwner(ctx, s.OwnerID)
		if err != nil {
			return fmt.Errorf("alloc: count %s's schedules: %w", s.Owner, err)
		}

		if err := quotas.AdmitSchedule(int(held)); err != nil {
			return err
		}

		if err := scheduleNameFreeTx(ctx, q, s.OwnerID, s.Name); err != nil {
			return err
		}

		return insertScheduleTx(ctx, q, &s)
	})
	if err != nil {
		return schedule.Schedule{}, err
	}

	return s, nil
}

// EditSchedule changes a schedule in one transaction, fenced on the epoch the caller read:
// edit sees it as the ledger holds it. What names it (its owner, repository and name) does
// not change; a changed rule or timezone anchors it again now, so its intervals count
// from the edit; a deleted schedule is not changed.
func (a *Allocator) EditSchedule(ctx context.Context, id string, epoch int64,
	edit func(s *schedule.Schedule) error,
) (schedule.Schedule, error) {
	var out schedule.Schedule

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		s, err := readScheduleTx(ctx, q, id)
		if err != nil {
			return err
		}

		if s.Epoch != epoch {
			return fmt.Errorf("%w: schedule %s is at epoch %d, not %d", ErrFenced, id, s.Epoch, epoch)
		}

		if s.Deleted() {
			return fmt.Errorf("%w: schedule %s is deleted", ErrScheduleRefused, s.Name)
		}

		before := s
		if err := edit(&s); err != nil {
			return err
		}

		if s.ID != before.ID || s.OwnerID != before.OwnerID || s.OrganisationID != before.OrganisationID ||
			s.RepositoryID != before.RepositoryID || s.Repository != before.Repository || s.Name != before.Name ||
			s.Owner != before.Owner || s.Organisation != before.Organisation || s.Agent != before.Agent {
			return fmt.Errorf("%w: a schedule's owner, repository, name and agent do not change", ErrScheduleRefused)
		}

		if err := checkSchedule(&s); err != nil {
			return fmt.Errorf("%w: %w", ErrScheduleRefused, err)
		}

		now := a.now()

		switch {
		case s.Deleted():
		case s.Rule != before.Rule || s.Timezone != before.Timezone:
			s.Anchor = now

			if err := nextSlotAfter(&s, now); err != nil {
				return err
			}
		case before.Paused() && !s.Paused():
			// A RESUMED SCHEDULE FIRES ITS NEXT SLOT FROM NOW, never every one it was paused across.
			if err := nextSlotAfter(&s, now); err != nil {
				return err
			}
		}

		s.UpdatedAt = now

		if err := setScheduleTx(ctx, q, &s); err != nil {
			return err
		}

		out = s

		return nil
	})

	return out, err
}

// Firing is what a slot's firing is judged by.
type Firing struct {
	// Grace is how long after its slot a run may still be fired: an older slot is missed.
	Grace time.Duration
	// Quotas are its owner's.
	Quotas schedule.Quotas
	// Homes says the deployment gives workspaces their owners' homes, where a run's agent
	// is signed in; without them no run is started.
	Homes bool
	// Guard, when set, refuses a run its owner asks now of the schedule as this transaction
	// reads it: what a caller allows only of some schedules is judged where it is recorded.
	Guard func(s schedule.Schedule) error
}

// FireSlot fires schedule id's due slot, once, in one transaction: a slot older than the
// grace is recorded missed and the schedule moves past every slot it missed; a slot within
// it is recorded skipped while the schedule's last run is open, refused by its owner's
// quotas or a home never proved, and otherwise firing. The schedule's next slot moves in
// the same transaction, and the ledger's index refuses a second run of one slot whatever
// this missed. False is a schedule with no slot due (paused, deleted, or not yet).
func (a *Allocator) FireSlot(ctx context.Context, id string, f Firing) (schedule.Run, bool, error) {
	var (
		run   schedule.Run
		fired bool
	)

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := refuseIfSealed(ctx, tx); err != nil {
			return err
		}

		q := state.WriteQueries(tx)

		s, err := readScheduleTx(ctx, q, id)
		if err != nil {
			return err
		}

		now := a.now()
		if s.Paused() || s.Deleted() || s.NextSlot.IsZero() || s.NextSlot.After(now) {
			return nil
		}

		slot := s.NextSlot

		if now.Sub(slot) > f.Grace {
			// MISSED, AS ONE RUN FOR THE STRETCH: the schedule moves to its first slot still
			// within the grace, which the next pass fires.
			run = newRun(&s, slot, false, now)
			run.State, run.Outcome, run.EndedAt = schedule.RunEnded, schedule.OutcomeMissed, now

			// THE FIRST SLOT NOT YET PAST ITS GRACE, one exactly at its grace among them.
			if err := nextSlotAfter(&s, now.Add(-f.Grace-time.Nanosecond)); err != nil {
				return err
			}
		} else {
			if run, err = a.admitTx(ctx, q, &s, slot, false, now, f); err != nil {
				return err
			}

			if err := nextSlotAfter(&s, slot); err != nil {
				return err
			}
		}

		if err := insertRunTx(ctx, q, &run); err != nil {
			return err
		}

		s.UpdatedAt = now

		fired = true

		return setScheduleTx(ctx, q, &s)
	})

	return run, fired, err
}

// RunNow fires schedule id once, now, at its owner's asking: judged as a slot within its
// grace is, and recorded whatever the judgement, so the owner reads why.
func (a *Allocator) RunNow(ctx context.Context, id string, f Firing) (schedule.Run, error) {
	var run schedule.Run

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		if err := refuseIfSealed(ctx, tx); err != nil {
			return err
		}

		q := state.WriteQueries(tx)

		s, err := readScheduleTx(ctx, q, id)
		if err != nil {
			return err
		}

		if s.Deleted() {
			return fmt.Errorf("%w: schedule %s is deleted", ErrScheduleRefused, s.Name)
		}

		if f.Guard != nil {
			if err := f.Guard(s); err != nil {
				return err
			}
		}

		now := a.now()

		if run, err = a.admitTx(ctx, q, &s, now, true, now, f); err != nil {
			return err
		}

		return insertRunTx(ctx, q, &run)
	})

	return run, err
}

// admitTx is a run of s for slot, judged: skipped while s has a run open, refused by its
// owner's quotas or a home never proved, firing otherwise.
func (a *Allocator) admitTx(ctx context.Context, q state.WriteOps, s *schedule.Schedule, slot time.Time,
	manual bool, now time.Time, f Firing,
) (schedule.Run, error) {
	run := newRun(s, slot, manual, now)

	open, err := q.CountOpenRunsOfSchedule(ctx, s.ID)
	if err != nil {
		return schedule.Run{}, fmt.Errorf("alloc: count schedule %s's open runs: %w", s.Name, err)
	}

	if open > 0 {
		run.State, run.Outcome, run.Reason, run.EndedAt = schedule.RunEnded, schedule.OutcomeSkipped,
			schedule.ReasonOverlap, now

		return run, nil
	}

	held, err := q.CountOpenAdmittedRunsOfOwner(ctx, s.OwnerID)
	if err != nil {
		return schedule.Run{}, fmt.Errorf("alloc: count %s's open runs: %w", s.Owner, err)
	}

	rows, err := q.ListAdmittedRunStartsOfOwner(ctx, ledgerdb.ListAdmittedRunStartsOfOwnerParams{
		OwnerID: s.OwnerID, Since: ts(now.Add(-24 * time.Hour)),
	})
	if err != nil {
		return schedule.Run{}, fmt.Errorf("alloc: read %s's runs in the day: %w", s.Owner, err)
	}

	starts := make([]time.Time, 0, len(rows))
	for _, r := range rows {
		t, err := time.Parse(timestampFormat, r)
		if err != nil {
			return schedule.Run{}, fmt.Errorf("alloc: a run's start %q: %w", r, err)
		}

		starts = append(starts, t)
	}

	if err := f.Quotas.AdmitRun(int(held), starts, now); err != nil {
		exceeded, ok := errors.AsType[*schedule.Exceeded](err)
		if !ok {
			return schedule.Run{}, err
		}

		run.State, run.Outcome, run.Reason, run.EndedAt = schedule.RunEnded, schedule.OutcomeRefused,
			exceeded.Reason(), now

		return run, nil
	}

	// A RUN STARTS ITS AGENT SIGNED IN, OR NOT AT ALL: the deployment gives homes, and one of
	// the owner's workspaces in the organisation proved its home mounted.
	proved := int64(0)
	if f.Homes {
		if proved, err = q.CountProvedHomesOfOwner(ctx, ledgerdb.CountProvedHomesOfOwnerParams{
			OwnerID: s.OwnerID, OrganisationID: s.OrganisationID,
		}); err != nil {
			return schedule.Run{}, fmt.Errorf("alloc: read %s's homes: %w", s.Owner, err)
		}
	}

	if proved == 0 {
		run.State, run.Outcome, run.Reason, run.EndedAt = schedule.RunEnded, schedule.OutcomeRefused,
			schedule.ReasonNoHome, now

		return run, nil
	}

	run.State, run.Admitted = schedule.RunFiring, true

	return run, nil
}

// newRun is a run of s for slot, with s's end as it stands.
func newRun(s *schedule.Schedule, slot time.Time, manual bool, now time.Time) schedule.Run {
	start := slot
	if manual {
		start = now
	}

	return schedule.Run{
		ScheduleID: s.ID, OwnerID: s.OwnerID, Slot: slot, Manual: manual, TimeLimit: s.TimeLimit, End: s.End,
		KeepHours: s.KeepHours, StartBy: start.Add(schedule.StartWindow), CreatedAt: now,
	}
}

// ScheduledStart is what a firing run's workspace is created with, its owner proved again
// and its golden and network resolved by the caller.
type ScheduledStart struct {
	Owner       ProvedOwner
	GoldenID    string
	Network     workspace.Network
	MaxPerOwner int
	MinWire     int
	CreatedBy   string
	// ScheduleEpoch is the revision of the schedule the proof was made from: an edit since
	// refuses the start (ErrScheduleChanged), which is proved again from the edit.
	ScheduleEpoch int64
	// Deadline is when the run may no longer start: a start past it is refused
	// (ErrStartWindowPassed), however long its proof or the writer took.
	Deadline time.Time
}

// StartRun creates run id's workspace in one transaction, fenced on the epoch the caller
// read: the workspace named for its slot (suffixed past a name already held), its task
// (the schedule's prompt and permission mode), and the run moved to starting with the
// workspace and its conversation. A refusal leaves the run firing, so a successor proves
// and starts it again; the transaction makes one workspace or none.
func (a *Allocator) StartRun(ctx context.Context, id string, epoch int64, st ScheduledStart) (
	schedule.Run, workspace.Workspace, error,
) {
	var (
		run schedule.Run
		ws  workspace.Workspace
	)

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		var err error

		run, err = readRunTx(ctx, q, id)
		if err != nil {
			return err
		}

		if run.Epoch != epoch {
			return fmt.Errorf("%w: run %s is at epoch %d, not %d", ErrFenced, id, run.Epoch, epoch)
		}

		if run.State != schedule.RunFiring {
			return fmt.Errorf("%w: run %s is %s, and only a firing run starts", ErrScheduleRefused, id, run.State)
		}

		s, err := readScheduleTx(ctx, q, run.ScheduleID)
		if err != nil {
			return err
		}

		now := a.now()

		switch {
		case s.Deleted():
			return fmt.Errorf("%w: %w: schedule %s was deleted", ErrScheduleRefused, ErrScheduleStopped, s.Name)
		case s.Paused():
			return fmt.Errorf("%w: %w: schedule %s was paused", ErrScheduleRefused, ErrScheduleStopped, s.Name)
		case s.Epoch != st.ScheduleEpoch:
			return fmt.Errorf("%w: schedule %s is at revision %d, not the %d proved", ErrScheduleChanged, s.Name,
				s.Epoch, st.ScheduleEpoch)
		case st.Deadline.IsZero() || now.After(st.Deadline):
			return fmt.Errorf("%w: run %s", ErrStartWindowPassed, id)
		}

		// THE OWNER PROVED AGAIN IS THE SCHEDULE'S, by GitHub's ids.
		if st.Owner.User != s.OwnerID || st.Owner.Organisation != s.OrganisationID ||
			st.Owner.Repository != s.RepositoryID {
			return fmt.Errorf("%w: the proof is not of schedule %s's owner and repository", ErrScheduleRefused,
				s.Name)
		}

		loc, err := time.LoadLocation(s.Timezone)
		if err != nil {
			return fmt.Errorf("%w: schedule %s's timezone: %w", ErrScheduleRefused, s.Name, err)
		}

		name, renamed, err := freeRunNameTx(ctx, q, &s, run.Slot, loc)
		if err != nil {
			return err
		}

		ws, _, err = a.createWorkspaceTx(ctx, tx, CreateRequest{
			Owner: s.Owner, Organisation: s.Organisation, OwnerID: s.OwnerID, OrganisationID: s.OrganisationID,
			Repository: s.Repository, RepositoryID: s.RepositoryID, Name: name, GoldenID: st.GoldenID,
			CreatedBy: st.CreatedBy, MaxPerOwner: st.MaxPerOwner, Network: st.Network, Ref: s.Ref,
			MinWire: st.MinWire,
		})
		if err != nil {
			return err
		}

		if err := q.InsertWorkspaceTask(ctx, ledgerdb.InsertWorkspaceTaskParams{
			WorkspaceID: ws.ID, Prompt: s.Prompt, PermissionMode: string(s.PermissionMode),
			CreatedAt: ts(now),
		}); err != nil {
			return fmt.Errorf("alloc: record workspace %s's task: %w", ws.Name, err)
		}

		run.State, run.WorkspaceID, run.WorkspaceName, run.Renamed = schedule.RunStarting, ws.ID, ws.Name, renamed
		run.Conversation, run.LaunchedAt, run.StartBy = ws.Conversation, now, now.Add(schedule.StartWindow)

		// THE COMPUTE IT WAS CREATED ON IS THE RUN'S: one its owner resumed it onto later is theirs.
		run.ComputeID = ws.CurrentCompute

		return setRunTx(ctx, q, &run)
	})
	if err != nil {
		return schedule.Run{}, workspace.Workspace{}, err
	}

	return run, ws, nil
}

// freeRunNameTx is the first of RunName's tries no open workspace of the owner holds.
func freeRunNameTx(ctx context.Context, q state.ReadOps, s *schedule.Schedule, slot time.Time,
	loc *time.Location,
) (string, bool, error) {
	for try := 1; try <= schedule.MaxNameTries; try++ {
		name := schedule.RunName(s.Name, slot, loc, try)

		held, err := q.CountOpenWorkspacesNamed(ctx, ledgerdb.CountOpenWorkspacesNamedParams{
			Organisation: s.Organisation, Owner: s.Owner, Name: name,
		})
		if err != nil {
			return "", false, fmt.Errorf("alloc: read whether %s is held: %w", name, err)
		}

		if held == 0 {
			return name, try > 1, nil
		}
	}

	return "", false, fmt.Errorf("%w: every name of schedule %s's run is held by an open workspace",
		ErrScheduleRefused, s.Name)
}

// runMoves is a run's state machine: forward only, and an ended run's observations and
// removal still written in place.
var runMoves = map[schedule.RunState][]schedule.RunState{
	schedule.RunFiring:   {schedule.RunFiring, schedule.RunStarting, schedule.RunEnding, schedule.RunEnded},
	schedule.RunStarting: {schedule.RunStarting, schedule.RunRunning, schedule.RunEnding, schedule.RunEnded},
	schedule.RunRunning:  {schedule.RunRunning, schedule.RunEnding, schedule.RunEnded},
	schedule.RunEnding:   {schedule.RunEnding, schedule.RunEnded},
	schedule.RunEnded:    {schedule.RunEnded},
}

// MoveRun changes run id in one transaction, fenced on the epoch the caller read: edit sees
// it as the ledger holds it. Its state moves forward only, an outcome is written once and
// is one of the closed set, and what names the run (its schedule, slot and workspace once
// set) does not change.
func (a *Allocator) MoveRun(ctx context.Context, id string, epoch int64, edit func(r *schedule.Run) error) (
	schedule.Run, error,
) {
	var out schedule.Run

	err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		r, err := readRunTx(ctx, q, id)
		if err != nil {
			return err
		}

		if r.Epoch != epoch {
			return fmt.Errorf("%w: run %s is at epoch %d, not %d", ErrFenced, id, r.Epoch, epoch)
		}

		before := r
		if err := edit(&r); err != nil {
			return err
		}

		switch {
		case !slices.Contains(runMoves[before.State], r.State):
			return fmt.Errorf("%w: run %s cannot move from %s to %s", ErrScheduleRefused, id, before.State, r.State)
		case r.ID != before.ID || r.ScheduleID != before.ScheduleID || !r.Slot.Equal(before.Slot) ||
			(before.WorkspaceID != "" && r.WorkspaceID != before.WorkspaceID) ||
			(before.ComputeID != "" && r.ComputeID != before.ComputeID) || (r.Admitted && !before.Admitted):
			return fmt.Errorf("%w: what names run %s does not change", ErrScheduleRefused, id)
		case before.Outcome != "" && r.Outcome != before.Outcome:
			return fmt.Errorf("%w: run %s ended %s, and an outcome is written once", ErrScheduleRefused, id,
				before.Outcome)
		case r.Outcome != "" && !r.Outcome.Known(), r.Reason != "" && !r.Reason.Known():
			return fmt.Errorf("%w: run %s's outcome or reason is not one of the closed set", ErrScheduleRefused, id)
		case (r.State == schedule.RunEnding || r.State == schedule.RunEnded) && r.Outcome == "":
			return fmt.Errorf("%w: run %s ends with an outcome", ErrScheduleRefused, id)
		}

		if r.State == schedule.RunEnded && r.EndedAt.IsZero() {
			r.EndedAt = a.now()
		}

		// A RUN ENDED BEFORE ITS WORKSPACE RAN TAKES ITS TASK WITH IT, in the same write, and
		// fences its compute while no launch has claimed it: a dispatch that read the task
		// before is refused at its claim, and one after asks its agent nothing, with no run to
		// bound it. A launch already claimed runs on, bounded by its run's guarded removal.
		if (before.State == schedule.RunFiring || before.State == schedule.RunStarting) &&
			(r.State == schedule.RunEnding || r.State == schedule.RunEnded) && r.WorkspaceID != "" {
			if err := q.DeleteWorkspaceTask(ctx, r.WorkspaceID); err != nil {
				return fmt.Errorf("alloc: drop run %s's task: %w", id, err)
			}

			if r.ComputeID != "" {
				if _, err := q.FenceWorkspaceComputeUnsent(ctx, r.ComputeID); err != nil {
					return fmt.Errorf("alloc: fence run %s's compute: %w", id, err)
				}
			}
		}

		if err := setRunTx(ctx, q, &r); err != nil {
			return err
		}

		out = r

		return nil
	})

	return out, err
}

// Schedule is one schedule, deleted or not.
func (a *Allocator) Schedule(ctx context.Context, id string) (schedule.Schedule, error) {
	var out schedule.Schedule

	err := a.db.View(ctx, func(q querier) error {
		var err error
		out, err = readScheduleTx(ctx, state.ReadQueries(q), id)

		return err
	})

	return out, err
}

// SchedulesOf is an owner's schedules by name, deleted ones when asked for, at most limit.
func (a *Allocator) SchedulesOf(ctx context.Context, ownerID int64, includeDeleted bool, limit int) (
	[]schedule.Schedule, error,
) {
	var out []schedule.Schedule

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListWorkspaceSchedulesOfOwner(ctx,
			ledgerdb.ListWorkspaceSchedulesOfOwnerParams{OwnerID: ownerID, IncludeDeleted: boolInt(includeDeleted),
				MaxRows: int64(limit)})
		if err != nil {
			return fmt.Errorf("alloc: list owner %d's schedules: %w", ownerID, err)
		}

		out, err = schedulesFrom(rows)

		return err
	})

	return out, err
}

// DueSchedules is every schedule whose next slot has come by now, earliest first, at most
// limit.
func (a *Allocator) DueSchedules(ctx context.Context, now time.Time, limit int) ([]schedule.Schedule, error) {
	var out []schedule.Schedule

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListDueWorkspaceSchedules(ctx,
			ledgerdb.ListDueWorkspaceSchedulesParams{Now: ts(now), MaxRows: int64(limit)})
		if err != nil {
			return fmt.Errorf("alloc: list the due schedules: %w", err)
		}

		out, err = schedulesFrom(rows)

		return err
	})

	return out, err
}

// ScheduleRun is one run.
func (a *Allocator) ScheduleRun(ctx context.Context, id string) (schedule.Run, error) {
	var out schedule.Run

	err := a.db.View(ctx, func(q querier) error {
		var err error
		out, err = readRunTx(ctx, state.ReadQueries(q), id)

		return err
	})

	return out, err
}

// ScheduleRuns is a schedule's runs, newest first, at most limit.
func (a *Allocator) ScheduleRuns(ctx context.Context, scheduleID string, limit int) ([]schedule.Run, error) {
	return a.listRuns(ctx, func(q state.ReadOps) ([]ledgerdb.WorkspaceScheduleRun, error) {
		return q.ListWorkspaceScheduleRuns(ctx, ledgerdb.ListWorkspaceScheduleRunsParams{
			ScheduleID: scheduleID, MaxRows: int64(limit),
		})
	})
}

// OpenScheduleRuns is every run not yet ended, oldest first.
func (a *Allocator) OpenScheduleRuns(ctx context.Context) ([]schedule.Run, error) {
	return a.listRuns(ctx, func(q state.ReadOps) ([]ledgerdb.WorkspaceScheduleRun, error) {
		return q.ListOpenWorkspaceScheduleRuns(ctx)
	})
}

// DueScheduleRemovals is every run whose kept workspace's removal has come by now and is
// not yet asked.
func (a *Allocator) DueScheduleRemovals(ctx context.Context, now time.Time) ([]schedule.Run, error) {
	return a.listRuns(ctx, func(q state.ReadOps) ([]ledgerdb.WorkspaceScheduleRun, error) {
		return q.ListDueWorkspaceScheduleRemovals(ctx, ts(now))
	})
}

// AskedScheduleRemovals is every run whose workspace's removal was asked and whose end is
// not yet known.
func (a *Allocator) AskedScheduleRemovals(ctx context.Context) ([]schedule.Run, error) {
	return a.listRuns(ctx, func(q state.ReadOps) ([]ledgerdb.WorkspaceScheduleRun, error) {
		return q.ListAskedWorkspaceScheduleRemovals(ctx)
	})
}

// OpenScheduleSuspensions are the ended runs whose workspace's suspend is due or asked, not
// yet proved moot.
func (a *Allocator) OpenScheduleSuspensions(ctx context.Context) ([]schedule.Run, error) {
	return a.listRuns(ctx, func(q state.ReadOps) ([]ledgerdb.WorkspaceScheduleRun, error) {
		return q.ListOpenWorkspaceScheduleSuspensions(ctx)
	})
}

func (a *Allocator) listRuns(ctx context.Context,
	list func(q state.ReadOps) ([]ledgerdb.WorkspaceScheduleRun, error),
) ([]schedule.Run, error) {
	var out []schedule.Run

	err := a.db.View(ctx, func(q querier) error {
		rows, err := list(state.ReadQueries(q))
		if err != nil {
			return fmt.Errorf("alloc: list scheduled runs: %w", err)
		}

		out = make([]schedule.Run, 0, len(rows))

		for i := range rows {
			r, err := runFrom(&rows[i])
			if err != nil {
				return err
			}

			out = append(out, r)
		}

		return nil
	})

	return out, err
}

// WorkspaceTask is what a workspace's create asked its agent to do: its prompt and
// permission mode, and false for a workspace asked nothing.
func (a *Allocator) WorkspaceTask(ctx context.Context, workspaceID string) (string, schedule.PermissionMode, bool,
	error,
) {
	var (
		task  ledgerdb.WorkspaceTask
		found bool
	)

	err := a.db.View(ctx, func(q querier) error {
		var err error

		task, err = state.ReadQueries(q).ReadWorkspaceTask(ctx, workspaceID)

		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("alloc: read workspace %s's task: %w", workspaceID, err)
		}

		found = true

		return nil
	})

	return task.Prompt, schedule.PermissionMode(task.PermissionMode), found, err
}

// checkSchedule refuses what no schedule may hold, naming the first thing.
func checkSchedule(s *schedule.Schedule) error {
	if err := schedule.CheckName(s.Name); err != nil {
		return err
	}

	if err := workspace.CheckOwner(s.Owner, s.Organisation, s.Repository); err != nil {
		return err
	}

	switch {
	case s.OwnerID <= 0 || s.OrganisationID <= 0 || s.RepositoryID <= 0:
		return errors.New("a schedule's owner, organisation and repository are recorded by GitHub's ids, " +
			"proved before it is created")
	case s.GoldenID != "" && workspace.CheckID(s.GoldenID) != nil:
		return errors.New("a schedule's golden is named by its id")
	case !s.Agent.Known():
		return fmt.Errorf("a schedule starts claude-code, not %q", boundDetail(string(s.Agent)))
	case !s.PermissionMode.Known():
		return fmt.Errorf("a schedule's permission mode is default, acceptEdits or bypassPermissions, not %q",
			boundDetail(string(s.PermissionMode)))
	case strings.TrimSpace(s.CreatedBy) == "":
		return errors.New("a schedule names who made it")
	}

	if err := schedule.CheckPrompt(s.Prompt); err != nil {
		return err
	}

	if err := s.Rule.Check(); err != nil {
		return err
	}

	if s.Timezone == "" {
		return errors.New("a schedule's timezone is an IANA zone")
	}

	if _, err := time.LoadLocation(s.Timezone); err != nil {
		return fmt.Errorf("a schedule's timezone is an IANA zone: %w", err)
	}

	return schedule.CheckEnd(s.TimeLimit, s.End, s.KeepHours)
}

// nextSlotAfter sets s's next slot to its rule's first after after, read in its timezone.
func nextSlotAfter(s *schedule.Schedule, after time.Time) error {
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return fmt.Errorf("%w: schedule %s's timezone: %w", ErrScheduleRefused, s.Name, err)
	}

	next, ok := s.Rule.Next(s.Anchor, after, loc)
	if !ok {
		return fmt.Errorf("%w: schedule %s's rule has no slot to come", ErrScheduleRefused, s.Name)
	}

	s.NextSlot = next

	return nil
}

// scheduleNameFreeTx refuses a name one of the owner's schedules, not deleted, holds.
func scheduleNameFreeTx(ctx context.Context, q state.ReadOps, ownerID int64, name string) error {
	rows, err := q.ListWorkspaceSchedulesOfOwner(ctx, ledgerdb.ListWorkspaceSchedulesOfOwnerParams{
		OwnerID: ownerID, IncludeDeleted: 0, MaxRows: 1 << 16,
	})
	if err != nil {
		return fmt.Errorf("alloc: list owner %d's schedules: %w", ownerID, err)
	}

	for i := range rows {
		if rows[i].Name == name {
			return fmt.Errorf("%w: you already have a schedule named %s", ErrScheduleRefused, name)
		}
	}

	return nil
}

func insertScheduleTx(ctx context.Context, q state.WriteOps, s *schedule.Schedule) error {
	if err := q.InsertWorkspaceSchedule(ctx, ledgerdb.InsertWorkspaceScheduleParams{
		ID: s.ID, Owner: s.Owner, Organisation: s.Organisation, OwnerID: s.OwnerID,
		OrganisationID: s.OrganisationID, Repository: s.Repository, RepositoryID: s.RepositoryID, Name: s.Name,
		Ref: s.Ref, GoldenID: s.GoldenID, Prompt: s.Prompt, Agent: string(s.Agent),
		PermissionMode: string(s.PermissionMode), TimeLimitS: int64(s.TimeLimit / time.Second),
		EndPolicy: string(s.End), KeepHours: int64(s.KeepHours), RuleInterval: int64(s.Rule.Interval),
		RuleUnit: string(s.Rule.Unit), RuleDays: int64(s.Rule.Days), RulePosition: string(s.Rule.Position),
		RuleKind: string(s.Rule.Kind), RuleAt: int64(s.Rule.At), Anchor: ts(s.Anchor), Timezone: s.Timezone,
		NextSlot: stampOrEmpty(s.NextSlot), CreatedBy: s.CreatedBy, CreatedAt: ts(s.CreatedAt),
	}); err != nil {
		return fmt.Errorf("alloc: record schedule %s: %w", s.Name, err)
	}

	return nil
}

// setScheduleTx writes s's mutable facts, fenced on the epoch it carries, and moves it.
func setScheduleTx(ctx context.Context, q state.WriteOps, s *schedule.Schedule) error {
	rows, err := q.SetWorkspaceSchedule(ctx, ledgerdb.SetWorkspaceScheduleParams{
		ID: s.ID, Epoch: s.Epoch, Ref: s.Ref, GoldenID: s.GoldenID, Prompt: s.Prompt,
		PermissionMode: string(s.PermissionMode), TimeLimitS: int64(s.TimeLimit / time.Second),
		EndPolicy: string(s.End), KeepHours: int64(s.KeepHours), RuleInterval: int64(s.Rule.Interval),
		RuleUnit: string(s.Rule.Unit), RuleDays: int64(s.Rule.Days), RulePosition: string(s.Rule.Position),
		RuleKind: string(s.Rule.Kind), RuleAt: int64(s.Rule.At), Anchor: ts(s.Anchor), Timezone: s.Timezone,
		NextSlot: stampOrEmpty(s.NextSlot), PausedAt: stampOrEmpty(s.PausedAt),
		DeletedAt: stampOrEmpty(s.DeletedAt), UpdatedAt: ts(s.UpdatedAt),
	})
	if err != nil {
		return fmt.Errorf("alloc: write schedule %s: %w", s.Name, err)
	}

	if rows == 0 {
		return fmt.Errorf("%w: schedule %s moved while it was being changed", ErrFenced, s.Name)
	}

	s.Epoch++

	return nil
}

// insertRunTx records r with a new id.
func insertRunTx(ctx context.Context, q state.WriteOps, r *schedule.Run) error {
	id, err := newLeaseID()
	if err != nil {
		return err
	}

	r.ID = id

	if err := q.InsertWorkspaceScheduleRun(ctx, ledgerdb.InsertWorkspaceScheduleRunParams{
		ID: r.ID, ScheduleID: r.ScheduleID, OwnerID: r.OwnerID, Slot: ts(r.Slot), Manual: boolInt(r.Manual),
		Admitted: boolInt(r.Admitted), State: string(r.State), Outcome: string(r.Outcome),
		Reason: string(r.Reason), TimeLimitS: int64(r.TimeLimit / time.Second), EndPolicy: string(r.End),
		KeepHours: int64(r.KeepHours), StartBy: ts(r.StartBy), EndedAt: stampOrEmpty(r.EndedAt),
		CreatedAt: ts(r.CreatedAt),
	}); err != nil {
		return fmt.Errorf("alloc: record schedule %s's run at %s: %w", r.ScheduleID, ts(r.Slot), err)
	}

	return nil
}

// setRunTx writes r's mutable facts, fenced on the epoch it carries, and moves it.
func setRunTx(ctx context.Context, q state.WriteOps, r *schedule.Run) error {
	rows, err := q.SetWorkspaceScheduleRun(ctx, ledgerdb.SetWorkspaceScheduleRunParams{
		ID: r.ID, Epoch: r.Epoch, State: string(r.State), Outcome: string(r.Outcome), Reason: string(r.Reason),
		Admitted: boolInt(r.Admitted), StartBy: ts(r.StartBy), WorkspaceID: r.WorkspaceID, ComputeID: r.ComputeID,
		WorkspaceName: r.WorkspaceName, Renamed: boolInt(r.Renamed), Conversation: r.Conversation,
		LaunchedAt: stampOrEmpty(r.LaunchedAt), StartedAt: stampOrEmpty(r.StartedAt),
		EndedAt:    stampOrEmpty(r.EndedAt),
		AgentState: r.AgentState, AgentEvent: r.AgentEvent, AgentAt: stampOrEmpty(r.AgentAt),
		AgentSeenAt: stampOrEmpty(r.AgentSeenAt), Branch: r.Branch, BranchPushed: r.BranchPushed,
		PrNumber: int64(r.PRNumber), PrUrl: r.PRURL, Removal: string(r.Removal),
		RemoveAfter: stampOrEmpty(r.RemoveAfter), RemovalDetail: boundDetail(r.RemovalDetail),
		Suspension: string(r.Suspension), AgentRestarts: int64(r.AgentRestarts),
		AgentOwnerStarts: int64(r.AgentOwnerStarts), AgentOwnerStartRequest: r.AgentOwnerStartRequest,
	})
	if err != nil {
		return fmt.Errorf("alloc: write run %s: %w", r.ID, err)
	}

	if rows == 0 {
		return fmt.Errorf("%w: run %s moved while it was being changed", ErrFenced, r.ID)
	}

	r.Epoch++

	return nil
}

func readScheduleTx(ctx context.Context, q state.ReadOps, id string) (schedule.Schedule, error) {
	row, err := q.ReadWorkspaceSchedule(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return schedule.Schedule{}, ErrScheduleNotFound
	}

	if err != nil {
		return schedule.Schedule{}, fmt.Errorf("alloc: read schedule %s: %w", id, err)
	}

	return scheduleFrom(&row)
}

func readRunTx(ctx context.Context, q state.ReadOps, id string) (schedule.Run, error) {
	row, err := q.ReadWorkspaceScheduleRun(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return schedule.Run{}, ErrScheduleRunNotFound
	}

	if err != nil {
		return schedule.Run{}, fmt.Errorf("alloc: read run %s: %w", id, err)
	}

	return runFrom(&row)
}

func schedulesFrom(rows []ledgerdb.WorkspaceSchedule) ([]schedule.Schedule, error) {
	out := make([]schedule.Schedule, 0, len(rows))

	for i := range rows {
		s, err := scheduleFrom(&rows[i])
		if err != nil {
			return nil, err
		}

		out = append(out, s)
	}

	return out, nil
}

// stamps parses each named timestamp, empty as zero; one that is not a timestamp is an
// unreadable row, never a zero time.
type stamps struct {
	row string
	err error
}

func (p *stamps) at(field, s string) time.Time {
	if s == "" || p.err != nil {
		return time.Time{}
	}

	t, err := time.Parse(timestampFormat, s)
	if err != nil {
		p.err = fmt.Errorf("alloc: %s's %s is not a timestamp: %w", p.row, field, err)
	}

	return t
}

func scheduleFrom(r *ledgerdb.WorkspaceSchedule) (schedule.Schedule, error) {
	p := stamps{row: "schedule " + r.ID}

	s := schedule.Schedule{
		ID: r.ID, Owner: r.Owner, Organisation: r.Organisation, OwnerID: r.OwnerID,
		OrganisationID: r.OrganisationID, Repository: r.Repository, RepositoryID: r.RepositoryID, Name: r.Name,
		Ref: r.Ref, GoldenID: r.GoldenID, Prompt: r.Prompt, Agent: schedule.Agent(r.Agent),
		PermissionMode: schedule.PermissionMode(r.PermissionMode), TimeLimit: time.Duration(r.TimeLimitS) * time.Second,
		End: schedule.EndPolicy(r.EndPolicy), KeepHours: int(r.KeepHours),
		Rule: schedule.Rule{Interval: int(r.RuleInterval), Unit: schedule.Unit(r.RuleUnit),
			Days: schedule.Days(r.RuleDays), Position: schedule.Position(r.RulePosition),
			Kind: schedule.DayKind(r.RuleKind), At: int(r.RuleAt)},
		Anchor: p.at("anchor", r.Anchor), Timezone: r.Timezone, NextSlot: p.at("next slot", r.NextSlot),
		PausedAt: p.at("pause", r.PausedAt), DeletedAt: p.at("deletion", r.DeletedAt), CreatedBy: r.CreatedBy,
		CreatedAt: p.at("creation", r.CreatedAt), UpdatedAt: p.at("update", r.UpdatedAt), Epoch: r.Epoch,
	}

	return s, p.err
}

func runFrom(r *ledgerdb.WorkspaceScheduleRun) (schedule.Run, error) {
	p := stamps{row: "run " + r.ID}

	run := schedule.Run{
		ID: r.ID, ScheduleID: r.ScheduleID, OwnerID: r.OwnerID, Slot: p.at("slot", r.Slot), Manual: r.Manual == 1,
		Admitted: r.Admitted == 1, State: schedule.RunState(r.State), Outcome: schedule.Outcome(r.Outcome),
		Reason: schedule.Reason(r.Reason), Epoch: r.Epoch, TimeLimit: time.Duration(r.TimeLimitS) * time.Second,
		End: schedule.EndPolicy(r.EndPolicy), KeepHours: int(r.KeepHours), StartBy: p.at("start bound", r.StartBy),
		WorkspaceID: r.WorkspaceID, ComputeID: r.ComputeID, WorkspaceName: r.WorkspaceName,
		Renamed: r.Renamed == 1, Conversation: r.Conversation, LaunchedAt: p.at("launch", r.LaunchedAt),
		StartedAt: p.at("start", r.StartedAt), EndedAt: p.at("end", r.EndedAt),
		AgentState: r.AgentState, AgentEvent: r.AgentEvent, AgentAt: p.at("agent's time", r.AgentAt),
		AgentSeenAt: p.at("agent's read", r.AgentSeenAt), Branch: r.Branch, BranchPushed: r.BranchPushed,
		PRNumber: int(r.PrNumber), PRURL: r.PrUrl, Removal: schedule.Removal(r.Removal),
		RemoveAfter: p.at("removal", r.RemoveAfter), RemovalDetail: r.RemovalDetail,
		Suspension: schedule.Suspension(r.Suspension),
		CreatedAt:  p.at("creation", r.CreatedAt), AgentRestarts: int(r.AgentRestarts),
		AgentOwnerStarts: int(r.AgentOwnerStarts), AgentOwnerStartRequest: r.AgentOwnerStartRequest,
	}

	return run, p.err
}

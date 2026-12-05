package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/schedule"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
)

// The schedules' wire types (#1321), the apiwire leaf's, which `billet ws schedule` reads
// without linking the server.
type (
	ScheduleRequest  = apiwire.ScheduleRequest
	ScheduleEdit     = apiwire.ScheduleEdit
	ScheduleResponse = apiwire.ScheduleResponse
	ScheduleList     = apiwire.ScheduleList
	RunResponse      = apiwire.RunResponse
	RunList          = apiwire.RunList
)

// ScheduleCreate is a new schedule as the API checked it, for the backend to prove and record.
type ScheduleCreate struct {
	Name, Repository, Ref, GoldenID, Prompt string
	Agent                                   schedule.Agent
	PermissionMode                          schedule.PermissionMode
	TimeLimit                               time.Duration
	End                                     schedule.EndPolicy
	KeepHours                               int
	Rule                                    schedule.Rule
}

// Schedules is where the API acts on schedules (#1321): the ledger and the proof of the
// owner, in a deployment. A method's error is alloc's, a *Refusal the backend worded, a
// *schedule.Exceeded, or anything else, which is could-not-tell.
type Schedules interface {
	// Create proves owner may write to the request's repository, by GitHub's ids, and records
	// the schedule against their quota.
	Create(ctx context.Context, owner WorkspaceOwner, req ScheduleCreate) (schedule.Schedule, error)
	Schedule(ctx context.Context, id string) (schedule.Schedule, error)
	SchedulesOf(ctx context.Context, ownerID int64, includeDeleted bool) ([]schedule.Schedule, error)
	Edit(ctx context.Context, id string, epoch int64, edit func(*schedule.Schedule) error) (schedule.Schedule, error)
	// RunNow fires the schedule now, refused by guard, when set, as the schedule stands in
	// the firing's own transaction.
	RunNow(ctx context.Context, id string, guard func(schedule.Schedule) error) (schedule.Run, error)
	Runs(ctx context.Context, scheduleID string, limit int) ([]schedule.Run, error)
	Run(ctx context.Context, id string) (schedule.Run, error)
	// Timezone is the zone every schedule is read in, the deployment's.
	Timezone() string
}

// PermissionBypass is the permission mode that lets an unattended agent do anything, which
// MCP never sets (#1321).
const PermissionBypass = string(schedule.PermissionBypass)

// ScheduleOps decides who may act on which schedule, and acts through the backend: a schedule
// is its owner's by GitHub's id, and another's is answered as one that does not exist.
type ScheduleOps struct {
	s   Schedules
	now func() time.Time
}

// NewScheduleOps is the operations over s on clock now; nil s is an edge that offers no
// schedules.
func NewScheduleOps(s Schedules, now func() time.Time) *ScheduleOps {
	return &ScheduleOps{s: s, now: now}
}

// The schedule routes' refusals.
var (
	refuseSchedulesNotOffered = &Refusal{http.StatusNotImplemented, CodeNotOffered,
		"this control plane's edge offers no schedules"}
	refuseNoSchedule         = &Refusal{http.StatusNotFound, CodeNotFound, "no such schedule"}
	refuseNoRun              = &Refusal{http.StatusNotFound, CodeNotFound, "no such run"}
	refuseScheduleUnreadable = &Refusal{http.StatusServiceUnavailable, CodeUnavailable,
		"the schedule could not be read or recorded just now; try again"}
	refuseScheduleMoved = &Refusal{http.StatusConflict, CodeConflict,
		"the schedule changed while this was asked; read it again"}
)

// maxRunsListed bounds a schedule's runs listed.
const maxRunsListed = 100

// owner is the person a grant acts for on schedules, or why it may not.
func (o *ScheduleOps) owner(g *webauth.Grant) (WorkspaceOwner, *Refusal) {
	if o == nil || o.s == nil {
		return WorkspaceOwner{}, refuseSchedulesNotOffered
	}

	if g.IsApplication() {
		return WorkspaceOwner{}, refuseApplicationOnPerson
	}

	if !g.Permits(webauth.ScopeWorkspaces) {
		return WorkspaceOwner{}, refuseNoScope
	}

	id, ok := g.Principal.GitHubID()
	login, named := g.Principal.GitHubLogin()
	if !ok || !named {
		return WorkspaceOwner{}, refuseNotGitHub
	}

	return WorkspaceOwner{Login: login, ID: id}, nil
}

// own is schedule id when it is owner's: another's, and one that does not exist, alike none.
func (o *ScheduleOps) own(ctx context.Context, owner WorkspaceOwner, id string) (schedule.Schedule, error) {
	if workspace.CheckID(id) != nil {
		return schedule.Schedule{}, refuseNoSchedule
	}

	s, err := o.s.Schedule(ctx, id)

	switch {
	case errors.Is(err, alloc.ErrScheduleNotFound):
		return schedule.Schedule{}, refuseNoSchedule
	case err != nil:
		return schedule.Schedule{}, scheduleRefusal(err)
	case s.OwnerID != owner.ID:
		return schedule.Schedule{}, refuseNoSchedule
	}

	return s, nil
}

// scheduleRefusal is err as the API answers it: a quota's refusal and a worded refusal as
// they are, a ledger's refusal in billet's words, a moved schedule as a conflict, and
// anything else could-not-tell.
func scheduleRefusal(err error) error {
	if exceeded, ok := errors.AsType[*schedule.Exceeded](err); ok {
		return exceeded
	}

	if refusal, ok := errors.AsType[*Refusal](err); ok {
		return refusal
	}

	switch {
	case errors.Is(err, alloc.ErrFenced):
		return refuseScheduleMoved
	case errors.Is(err, alloc.ErrScheduleRefused):
		return &Refusal{http.StatusBadRequest, CodeBadRequest, err.Error()}
	}

	return refuseScheduleUnreadable
}

// List is the caller's schedules by name, deleted ones when asked for.
func (o *ScheduleOps) List(ctx context.Context, g *webauth.Grant, includeDeleted bool) (ScheduleList, error) {
	owner, refused := o.owner(g)
	if refused != nil {
		return ScheduleList{}, refused
	}

	list, err := o.s.SchedulesOf(ctx, owner.ID, includeDeleted)
	if err != nil {
		return ScheduleList{}, scheduleRefusal(err)
	}

	out := ScheduleList{Schedules: make([]ScheduleResponse, 0, len(list))}

	for i := range list {
		// THE ROW'S OWN ID DECIDES, whatever the backend was asked.
		if list[i].OwnerID == owner.ID {
			out.Schedules = append(out.Schedules, o.response(&list[i]))
		}
	}

	return out, nil
}

// Get is one of the caller's schedules.
func (o *ScheduleOps) Get(ctx context.Context, g *webauth.Grant, id string) (ScheduleResponse, error) {
	owner, refused := o.owner(g)
	if refused != nil {
		return ScheduleResponse{}, refused
	}

	s, err := o.own(ctx, owner, id)
	if err != nil {
		return ScheduleResponse{}, err
	}

	return o.response(&s), nil
}

// Create records a schedule of the caller's, its owner proved able to write to its
// repository by GitHub's ids before anything is recorded.
func (o *ScheduleOps) Create(ctx context.Context, g *webauth.Grant, req ScheduleRequest) (ScheduleResponse, error) {
	owner, refused := o.owner(g)
	if refused != nil {
		return ScheduleResponse{}, refused
	}

	create, err := parseCreate(req)
	if err != nil {
		return ScheduleResponse{}, &Refusal{http.StatusBadRequest, CodeBadRequest, err.Error()}
	}

	s, err := o.s.Create(ctx, owner, create)
	if err != nil {
		return ScheduleResponse{}, scheduleRefusal(err)
	}

	return o.response(&s), nil
}

// Edit changes one of the caller's schedules: each member the edit gives replaces the
// schedule's, Paused pauses or resumes it.
func (o *ScheduleOps) Edit(ctx context.Context, g *webauth.Grant, id string, edit ScheduleEdit) (ScheduleResponse,
	error,
) {
	return o.EditGuarded(ctx, g, id, edit, nil)
}

// ScheduleGuard refuses an act on a schedule, judged on the schedule as the act's own
// transaction reads it: what a caller allows only of some schedules (MCP, of one in
// bypassPermissions) is never judged on an earlier read.
type ScheduleGuard func(mode string, edit ScheduleEdit) *Refusal

// EditGuarded is Edit, refused by guard as the schedule stands in the edit's transaction.
func (o *ScheduleOps) EditGuarded(ctx context.Context, g *webauth.Grant, id string, edit ScheduleEdit,
	guard ScheduleGuard,
) (ScheduleResponse, error) {
	owner, refused := o.owner(g)
	if refused != nil {
		return ScheduleResponse{}, refused
	}

	s, err := o.own(ctx, owner, id)
	if err != nil {
		return ScheduleResponse{}, err
	}

	now := o.now()

	after, err := o.s.Edit(ctx, s.ID, s.Epoch, func(s *schedule.Schedule) error {
		if guard != nil {
			if r := guard(string(s.PermissionMode), edit); r != nil {
				return r
			}
		}

		return applyEdit(s, edit, now)
	})
	if err != nil {
		return ScheduleResponse{}, scheduleRefusal(err)
	}

	return o.response(&after), nil
}

// Delete deletes one of the caller's schedules: it fires nothing again, and keeps its runs'
// history.
func (o *ScheduleOps) Delete(ctx context.Context, g *webauth.Grant, id string) (ScheduleResponse, error) {
	owner, refused := o.owner(g)
	if refused != nil {
		return ScheduleResponse{}, refused
	}

	s, err := o.own(ctx, owner, id)
	if err != nil {
		return ScheduleResponse{}, err
	}

	now := o.now()

	after, err := o.s.Edit(ctx, s.ID, s.Epoch, func(s *schedule.Schedule) error {
		s.DeletedAt = now

		return nil
	})
	if err != nil {
		return ScheduleResponse{}, scheduleRefusal(err)
	}

	return o.response(&after), nil
}

// RunNow fires one of the caller's schedules now, recorded whatever its owner's quotas say.
func (o *ScheduleOps) RunNow(ctx context.Context, g *webauth.Grant, id string) (RunResponse, error) {
	return o.RunNowGuarded(ctx, g, id, nil)
}

// RunNowGuarded is RunNow, refused by guard as the schedule stands in the firing's
// transaction.
func (o *ScheduleOps) RunNowGuarded(ctx context.Context, g *webauth.Grant, id string, guard ScheduleGuard) (
	RunResponse, error,
) {
	owner, refused := o.owner(g)
	if refused != nil {
		return RunResponse{}, refused
	}

	s, err := o.own(ctx, owner, id)
	if err != nil {
		return RunResponse{}, err
	}

	var check func(schedule.Schedule) error
	if guard != nil {
		check = func(s schedule.Schedule) error {
			// NEVER A TYPED NIL: a nil *Refusal as an error is not nil.
			r := guard(string(s.PermissionMode), ScheduleEdit{})
			if r == nil {
				return nil
			}

			return r
		}
	}

	run, err := o.s.RunNow(ctx, s.ID, check)
	if err != nil {
		return RunResponse{}, scheduleRefusal(err)
	}

	return runResponse(&run), nil
}

// Runs is one of the caller's schedules' runs, newest first.
func (o *ScheduleOps) Runs(ctx context.Context, g *webauth.Grant, id string) (RunList, error) {
	owner, refused := o.owner(g)
	if refused != nil {
		return RunList{}, refused
	}

	s, err := o.own(ctx, owner, id)
	if err != nil {
		return RunList{}, err
	}

	runs, err := o.s.Runs(ctx, s.ID, maxRunsListed)
	if err != nil {
		return RunList{}, scheduleRefusal(err)
	}

	out := RunList{Runs: make([]RunResponse, 0, len(runs))}

	for i := range runs {
		if runs[i].ScheduleID == s.ID {
			out.Runs = append(out.Runs, runResponse(&runs[i]))
		}
	}

	return out, nil
}

// Run is one run of one of the caller's schedules.
func (o *ScheduleOps) Run(ctx context.Context, g *webauth.Grant, id, runID string) (RunResponse, error) {
	owner, refused := o.owner(g)
	if refused != nil {
		return RunResponse{}, refused
	}

	s, err := o.own(ctx, owner, id)
	if err != nil {
		return RunResponse{}, err
	}

	if workspace.CheckID(runID) != nil {
		return RunResponse{}, refuseNoRun
	}

	run, err := o.s.Run(ctx, runID)

	switch {
	case errors.Is(err, alloc.ErrScheduleRunNotFound), err == nil && run.ScheduleID != s.ID:
		return RunResponse{}, refuseNoRun
	case err != nil:
		return RunResponse{}, scheduleRefusal(err)
	}

	return runResponse(&run), nil
}

// response is s as its owner reads it.
func (o *ScheduleOps) response(s *schedule.Schedule) ScheduleResponse {
	out := ScheduleResponse{
		ID: s.ID, Name: s.Name, Repository: s.Repository, Ref: s.Ref, Golden: s.GoldenID, Prompt: s.Prompt,
		Agent: string(s.Agent), PermissionMode: string(s.PermissionMode), TimeLimit: s.TimeLimit.String(),
		End: string(s.End), KeepHours: s.KeepHours, Rule: wireRule(s.Rule), Description: s.Rule.Describe(),
		Timezone: s.Timezone, Paused: s.Paused(), Deleted: s.Deleted(), CreatedAt: stampAt(s.CreatedAt),
		UpdatedAt: stampAt(s.UpdatedAt),
	}

	if s.PermissionMode == schedule.PermissionDefault {
		out.PermissionNote = schedule.DefaultModeNote
	}

	if !s.Paused() && !s.Deleted() && !s.NextSlot.IsZero() {
		out.NextRunAt = stampAt(s.NextSlot)
		out.NextRunIn = schedule.Relative(o.now(), s.NextSlot)
	}

	return out
}

// sessionURL is where a run's agent's Remote Control session is listed: the owner's
// claude.ai/code, under its workspace's name.
const sessionURL = "https://claude.ai/code"

func runResponse(r *schedule.Run) RunResponse {
	out := RunResponse{
		ID: r.ID, ScheduleID: r.ScheduleID, Slot: stampAt(r.Slot), Manual: r.Manual, State: string(r.State),
		Outcome: string(r.Outcome), Reason: string(r.Reason), WorkspaceID: r.WorkspaceID,
		WorkspaceName: r.WorkspaceName, Renamed: r.Renamed, Conversation: r.Conversation,
		StartedAt: stampOrNone(r.StartedAt), EndedAt: stampOrNone(r.EndedAt), AgentState: r.AgentState,
		AgentRestarts: r.AgentRestarts, AgentOwnerStarts: r.AgentOwnerStarts,
		Branch: r.Branch, BranchPushed: r.BranchPushed, PRNumber: r.PRNumber, PRURL: r.PRURL,
		Removal: string(r.Removal), RemovalDetail: r.RemovalDetail, RemoveAfter: stampOrNone(r.RemoveAfter),
		Suspension: string(r.Suspension), CreatedAt: stampAt(r.CreatedAt),
	}

	if r.WorkspaceName != "" {
		out.SessionTitle, out.SessionURL = r.WorkspaceName, sessionURL
	}

	return out
}

func stampAt(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func stampOrNone(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return stampAt(t)
}

// dayWords are the weekdays as a rule names them, Monday first, as schedule.Days orders them.
var dayWords = []string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}

func wireRule(r schedule.Rule) apiwire.ScheduleRule {
	out := apiwire.ScheduleRule{Interval: r.Interval, Unit: string(r.Unit), Position: string(r.Position),
		Day: string(r.Kind), At: fmt.Sprintf("%02d:%02d", r.At/60, r.At%60)}

	for i, d := range dayWords {
		if r.Days&(schedule.Days(1)<<i) != 0 {
			out.Days = append(out.Days, d)
		}
	}

	return out
}

// parseRule is a wire rule as the ledger keeps one, refused where Rule.Check refuses it.
func parseRule(w apiwire.ScheduleRule) (schedule.Rule, error) {
	r := schedule.Rule{Interval: w.Interval, Unit: schedule.Unit(w.Unit), Position: schedule.Position(w.Position),
		Kind: schedule.DayKind(w.Day)}

	for _, d := range w.Days {
		i := slices.Index(dayWords, d)
		if i < 0 {
			return schedule.Rule{}, fmt.Errorf("a rule's days are monday to sunday, not %q", boundedWord(d))
		}

		r.Days |= schedule.Days(1) << i
	}

	at, err := parseAt(w.At)
	if err != nil {
		return schedule.Rule{}, err
	}

	r.At = at

	return r, r.Check()
}

// parseAt is HH:MM as minutes of the day.
func parseAt(s string) (int, error) {
	h, m, ok := strings.Cut(s, ":")
	hour, herr := strconv.Atoi(h)
	minute, merr := strconv.Atoi(m)

	if !ok || len(h) != 2 || len(m) != 2 || herr != nil || merr != nil || hour < 0 || hour > 23 || minute < 0 ||
		minute > 59 {
		return 0, fmt.Errorf("a rule's time is HH:MM, not %q", boundedWord(s))
	}

	return hour*60 + minute, nil
}

// parseCreate is a request as the backend takes it, refused where the schedule's rules refuse
// it, before GitHub is asked anything.
func parseCreate(req ScheduleRequest) (ScheduleCreate, error) {
	rule, err := parseRule(req.Rule)
	if err != nil {
		return ScheduleCreate{}, err
	}

	agent := schedule.Agent(req.Agent)
	if agent == "" {
		agent = schedule.AgentClaudeCode
	}

	mode := schedule.PermissionMode(req.PermissionMode)
	if mode == "" {
		mode = schedule.PermissionDefault
	}

	end := schedule.EndPolicy(req.End)
	if end == "" {
		end = schedule.EndDestroy
	}

	limit := schedule.DefaultTimeLimit
	if req.TimeLimit != "" {
		if limit, err = time.ParseDuration(req.TimeLimit); err != nil {
			return ScheduleCreate{}, fmt.Errorf("a time limit is a Go duration such as 1h, not %q",
				boundedWord(req.TimeLimit))
		}
	}

	c := ScheduleCreate{Name: req.Name, Repository: req.Repository, Ref: req.Ref, GoldenID: req.Golden,
		Prompt: req.Prompt, Agent: agent, PermissionMode: mode, TimeLimit: limit, End: end, KeepHours: req.KeepHours,
		Rule: rule}

	if err := checkCreate(&c); err != nil {
		return ScheduleCreate{}, err
	}

	return c, nil
}

func checkCreate(c *ScheduleCreate) error {
	switch {
	case !c.Agent.Known():
		return fmt.Errorf("a schedule starts claude-code, not %q", boundedWord(string(c.Agent)))
	case !c.PermissionMode.Known():
		return fmt.Errorf("a permission mode is default, acceptEdits or bypassPermissions, not %q",
			boundedWord(string(c.PermissionMode)))
	case c.GoldenID != "" && workspace.CheckID(c.GoldenID) != nil:
		return errors.New("a golden is named by its id")
	}

	if err := schedule.CheckName(c.Name); err != nil {
		return err
	}

	org, _, found := strings.Cut(c.Repository, "/")
	if !found || workspace.CheckOwner(org, org, c.Repository) != nil {
		return errors.New("a schedule's repository is owner/name")
	}

	if err := guestclone.CheckRef(c.Ref); err != nil {
		return err
	}

	if err := schedule.CheckPrompt(c.Prompt); err != nil {
		return err
	}

	return schedule.CheckEnd(c.TimeLimit, c.End, c.KeepHours)
}

// applyEdit changes s as edit asks, at now.
func applyEdit(s *schedule.Schedule, edit ScheduleEdit, now time.Time) error {
	if edit.Ref != nil {
		if err := guestclone.CheckRef(*edit.Ref); err != nil {
			return fmt.Errorf("%w: %w", alloc.ErrScheduleRefused, err)
		}

		s.Ref = *edit.Ref
	}

	if edit.Golden != nil {
		s.GoldenID = *edit.Golden
	}

	if edit.Prompt != nil {
		s.Prompt = *edit.Prompt
	}

	if edit.PermissionMode != nil {
		s.PermissionMode = schedule.PermissionMode(*edit.PermissionMode)
	}

	if edit.TimeLimit != nil {
		d, err := time.ParseDuration(*edit.TimeLimit)
		if err != nil {
			return fmt.Errorf("%w: a time limit is a Go duration such as 1h", alloc.ErrScheduleRefused)
		}

		s.TimeLimit = d
	}

	if edit.End != nil {
		s.End = schedule.EndPolicy(*edit.End)
		if s.End != schedule.EndKeepHours {
			s.KeepHours = 0
		}
	}

	if edit.KeepHours != nil {
		s.KeepHours = *edit.KeepHours
	}

	if edit.Rule != nil {
		rule, err := parseRule(*edit.Rule)
		if err != nil {
			return fmt.Errorf("%w: %w", alloc.ErrScheduleRefused, err)
		}

		s.Rule = rule
	}

	if edit.Paused != nil {
		switch {
		case *edit.Paused && !s.Paused():
			s.PausedAt = now
		case !*edit.Paused:
			s.PausedAt = time.Time{}
		}
	}

	return nil
}

// boundedWord is a word a request gave, cut short for billet's words.
func boundedWord(s string) string {
	const limit = 40

	if len(s) > limit {
		return s[:limit] + "..."
	}

	return s
}

// RefusalOf is a schedule operation's error as one refusal, for a caller that answers with
// one alone (MCP's tools): an owner's quota as 429 naming it, a worded refusal as it is, and
// anything else could-not-tell.
func RefusalOf(err error) *Refusal {
	if err == nil {
		return nil
	}

	if exceeded, ok := errors.AsType[*schedule.Exceeded](err); ok {
		return &Refusal{http.StatusTooManyRequests, CodeQuotaExceeded, exceeded.Error()}
	}

	if refusal, ok := errors.AsType[*Refusal](err); ok {
		return refusal
	}

	return refuseScheduleUnreadable
}

// The schedule routes' handlers.

func (a *API) scheduleAnswer(w http.ResponseWriter, status int, v any, err error) {
	if err == nil {
		WriteJSON(w, status, v)

		return
	}

	if exceeded, ok := errors.AsType[*schedule.Exceeded](err); ok {
		writeScheduleQuota(w, exceeded)

		return
	}

	refusal, ok := errors.AsType[*Refusal](err)
	if !ok {
		refusal = refuseScheduleUnreadable
	}

	a.writeRefusal(w, refusal)
}

// writeScheduleQuota answers a request an owner's schedule quota refused, as
// WriteQuotaRefusal answers an application's: 429 naming the quota.
func writeScheduleQuota(w http.ResponseWriter, e *schedule.Exceeded) {
	if e.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int((e.RetryAfter+time.Second-1)/time.Second)))
	}

	WriteJSON(w, http.StatusTooManyRequests, ErrorResponse{Error: ErrorBody{Code: CodeQuotaExceeded,
		Message: e.Error(), Quota: e.Which}})
}

func (a *API) listSchedules(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	all := r.URL.Query().Get("all")
	if all != "" && all != "true" && all != "false" {
		WriteError(w, http.StatusBadRequest, CodeBadRequest, "all is true or false")

		return
	}

	list, err := a.schedules.List(r.Context(), g, all == "true")
	a.scheduleAnswer(w, http.StatusOK, list, err)
}

func (a *API) getSchedule(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	s, err := a.schedules.Get(r.Context(), g, r.PathValue("id"))
	a.scheduleAnswer(w, http.StatusOK, s, err)
}

func (a *API) createSchedule(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	if _, refused := a.schedules.owner(g); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	var req ScheduleRequest
	if refused := readBody(r, &req); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	s, err := a.schedules.Create(r.Context(), g, req)
	a.scheduleAnswer(w, http.StatusCreated, s, err)
}

func (a *API) editSchedule(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	if _, refused := a.schedules.owner(g); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	var edit ScheduleEdit
	if refused := readBody(r, &edit); refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	s, err := a.schedules.Edit(r.Context(), g, r.PathValue("id"), edit)
	a.scheduleAnswer(w, http.StatusOK, s, err)
}

func (a *API) deleteSchedule(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	s, err := a.schedules.Delete(r.Context(), g, r.PathValue("id"))
	a.scheduleAnswer(w, http.StatusOK, s, err)
}

func (a *API) runScheduleNow(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	run, err := a.schedules.RunNow(r.Context(), g, r.PathValue("id"))
	a.scheduleAnswer(w, http.StatusAccepted, run, err)
}

func (a *API) listScheduleRuns(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	runs, err := a.schedules.Runs(r.Context(), g, r.PathValue("id"))
	a.scheduleAnswer(w, http.StatusOK, runs, err)
}

func (a *API) getScheduleRun(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	run, err := a.schedules.Run(r.Context(), g, r.PathValue("id"), r.PathValue("run"))
	a.scheduleAnswer(w, http.StatusOK, run, err)
}

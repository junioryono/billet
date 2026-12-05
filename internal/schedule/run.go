package schedule

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// RunState is where one run of a schedule is. Every state but RunEnded is bounded, and each
// ends in an outcome, so one run held up never silences its schedule.
type RunState string

// The run states, in the order a run passes them.
const (
	// RunFiring is a slot taken: its owner is still to be proved, and its workspace made.
	RunFiring RunState = "firing"
	// RunStarting is a workspace made for the run, not yet proved running.
	RunStarting RunState = "starting"
	// RunRunning is a workspace proved running, its agent asked to work on the prompt.
	RunRunning RunState = "running"
	// RunEnding is an outcome decided, its observations and its end policy still to carry.
	RunEnding RunState = "ending"
	// RunEnded is a run with nothing more to do.
	RunEnded RunState = "ended"
)

// Outcome is how a run ended.
type Outcome string

// The outcomes, a closed set.
const (
	// OutcomeFinished is a run whose agent's hooks recorded it finished after it began: the
	// guest's word, which ends only this run.
	OutcomeFinished Outcome = "finished"
	// OutcomeTimedOut is a run that reached its time limit.
	OutcomeTimedOut Outcome = "timed_out"
	// OutcomeFailed is a run that could not start or run; Reason says why.
	OutcomeFailed Outcome = "failed"
	// OutcomeRefused is a slot refused before anything started; Reason says why.
	OutcomeRefused Outcome = "refused"
	// OutcomeSkipped is a slot that came while the schedule's last run was still open.
	OutcomeSkipped Outcome = "skipped"
	// OutcomeMissed is a slot the control plane did not reach within its grace.
	OutcomeMissed Outcome = "missed"
	// OutcomeEndedEarly is a run whose workspace stopped running before it ended: its owner
	// suspended or removed it.
	OutcomeEndedEarly Outcome = "ended_early"
)

// Reason is why a run was refused, skipped or failed: a closed set, never a message of
// anyone else's.
type Reason string

// The reasons.
const (
	ReasonOverlap           Reason = "overlap"
	ReasonConcurrentRuns    Reason = "quota_concurrent_runs"
	ReasonRunsPerDay        Reason = "quota_runs_per_day"
	ReasonNoHome            Reason = "no_home"
	ReasonNoWriteAccess     Reason = "no_write_access"
	ReasonGitHubUnanswered  Reason = "github_unanswered"
	ReasonNoCapacity        Reason = "no_capacity"
	ReasonNoGolden          Reason = "no_golden"
	ReasonWorkspaceCap      Reason = "workspace_cap"
	ReasonStartWindowPassed Reason = "start_window_passed"
	ReasonStartTimeout      Reason = "start_timeout"
	ReasonWorkspaceFailed   Reason = "workspace_failed"
	ReasonAgentNotStarted   Reason = "agent_not_started"
	// ReasonAgentExited is a run whose agent exited for good before it finished (#1391): by
	// its own choice, its stop, or a crash its guest's supervisor stopped restarting.
	ReasonAgentExited Reason = "agent_exited"
	// ReasonScheduleDeleted and ReasonSchedulePaused end a run fired before its schedule
	// was deleted or paused, which then starts nothing.
	ReasonScheduleDeleted Reason = "schedule_deleted"
	ReasonSchedulePaused  Reason = "schedule_paused"
	// ReasonGoldenNetwork is a golden whose default network the deployment's no longer
	// allows.
	ReasonGoldenNetwork Reason = "golden_network"
)

// EndPolicy is what becomes of a run's workspace when the run ends.
type EndPolicy string

// The end policies.
const (
	// EndDestroy asks the workspace's guarded removal at the run's end: refused, and
	// reported, while its checkout holds work nowhere else.
	EndDestroy EndPolicy = "destroy"
	// EndKeepHours keeps the workspace KeepHours, then asks its guarded removal.
	EndKeepHours EndPolicy = "keep_hours"
	// EndKeep leaves the workspace to its owner.
	EndKeep EndPolicy = "keep"
)

// Removal is what became of a run's workspace's removal, as the ledger proves it.
type Removal string

// The removals.
const (
	// RemovalRequested is a guarded removal asked, its end not yet known.
	RemovalRequested Removal = "requested"
	// RemovalRemoved is the workspace proved destroyed.
	RemovalRemoved Removal = "removed"
	// RemovalRefused is a removal refused, its workspace's refusal recorded beside it.
	RemovalRefused Removal = "refused"
	// RemovalUnread is a removal due on a workspace that no longer runs, left to its owner.
	RemovalUnread Removal = "unread"
)

// Suspension is what became of the suspend that stops the agent of a run billet ended
// before its agent finished, whose workspace stays: a closed set. A suspend stops the
// workspace's VM, and its agent with it, keeping everything it did until its owner resumes
// it. Due, requested and refused stay open until the workspace proves it moot.
type Suspension string

// The suspensions.
const (
	// SuspensionDue is a stop the run's end recorded, not yet taken by the ledger.
	SuspensionDue Suspension = "due"
	// SuspensionRequested is a suspend the ledger took, not yet carried out.
	SuspensionRequested Suspension = "requested"
	// SuspensionDone is a workspace no longer running on the run's compute, whoever
	// stopped it: its agent no longer runs there.
	SuspensionDone Suspension = "done"
	// SuspensionRefused is a suspend the workspace's host, in contact, said it cannot carry
	// out now: its agent runs on, and the suspend is asked again while it stays open.
	SuspensionRefused Suspension = "refused"
)

// PermissionMode is how the agent asks for a tool's permission on an unattended run.
type PermissionMode string

// The permission modes a schedule may name, Claude Code's own words.
const (
	// PermissionDefault asks for every tool not already allowed: an unattended run waits
	// for an approval nobody gives.
	PermissionDefault PermissionMode = "default"
	// PermissionAcceptEdits accepts the agent's edits and asks for the rest.
	PermissionAcceptEdits PermissionMode = "acceptEdits"
	// PermissionAuto runs what Claude Code's own classifier judges safe and blocks the rest,
	// asking nobody: the mode an unattended run works in.
	PermissionAuto PermissionMode = "auto"
	// PermissionBypass asks for nothing.
	PermissionBypass PermissionMode = "bypassPermissions"
)

// DefaultModeNote is what the CLI and the editor say beside a schedule whose mode is the
// default.
const DefaultModeNote = "The default permission mode asks before most tools, so an unattended run waits for an " +
	"approval nobody gives; choose acceptEdits or bypassPermissions for a run that works alone."

// Agent is the coding agent a schedule's runs start.
type Agent string

// AgentClaudeCode is Claude Code, the one agent a schedule may start (#1325 asks for Codex).
const AgentClaudeCode Agent = "claude-code"

// closed holds each closed set's members, for Check.
var closed = struct {
	outcomes []Outcome
	reasons  []Reason
	policies []EndPolicy
	modes    []PermissionMode
	agents   []Agent
}{
	outcomes: []Outcome{OutcomeFinished, OutcomeTimedOut, OutcomeFailed, OutcomeRefused, OutcomeSkipped,
		OutcomeMissed, OutcomeEndedEarly},
	reasons: []Reason{ReasonOverlap, ReasonConcurrentRuns, ReasonRunsPerDay, ReasonNoHome, ReasonNoWriteAccess,
		ReasonGitHubUnanswered, ReasonNoCapacity, ReasonNoGolden, ReasonWorkspaceCap, ReasonStartWindowPassed,
		ReasonStartTimeout, ReasonWorkspaceFailed, ReasonAgentNotStarted, ReasonAgentExited, ReasonScheduleDeleted,
		ReasonSchedulePaused, ReasonGoldenNetwork},
	policies: []EndPolicy{EndDestroy, EndKeepHours, EndKeep},
	modes:    []PermissionMode{PermissionDefault, PermissionAcceptEdits, PermissionAuto, PermissionBypass},
	agents:   []Agent{AgentClaudeCode},
}

// Known says o is one of the outcomes.
func (o Outcome) Known() bool { return slices.Contains(closed.outcomes, o) }

// Known says r is one of the reasons.
func (r Reason) Known() bool { return slices.Contains(closed.reasons, r) }

// Known says p is one of the end policies.
func (p EndPolicy) Known() bool { return slices.Contains(closed.policies, p) }

// Known says m is one of the permission modes.
func (m PermissionMode) Known() bool { return slices.Contains(closed.modes, m) }

// Known says a is an agent a schedule may start.
func (a Agent) Known() bool { return slices.Contains(closed.agents, a) }

// The bounds of what a schedule asks of its runs.
const (
	// DefaultTimeLimit is how long a run may run when its schedule names nothing.
	DefaultTimeLimit = time.Hour
	// MinTimeLimit and MaxTimeLimit bound a run's time limit.
	MinTimeLimit = 5 * time.Minute
	MaxTimeLimit = 24 * time.Hour
	// MaxKeepHours bounds EndKeepHours: a week.
	MaxKeepHours = 7 * 24
	// StartWindow is how long after its workspace is created a run may take to be proved
	// running.
	StartWindow = 30 * time.Minute
	// AgentStartWindow is how long after its workspace was proved running a run's agent may
	// take to record that it took the prompt.
	AgentStartWindow = 10 * time.Minute
)

// CheckEnd says a time limit and an end policy are ones a schedule may name: the limit
// within its bounds, a policy of the set, and keep hours named only by EndKeepHours, from 1
// to MaxKeepHours.
func CheckEnd(limit time.Duration, policy EndPolicy, keepHours int) error {
	switch {
	case limit < MinTimeLimit || limit > MaxTimeLimit:
		return fmt.Errorf("schedule: a run's time limit is %v to %v, not %v", MinTimeLimit, MaxTimeLimit, limit)
	case !policy.Known():
		return fmt.Errorf("schedule: a run ends by destroy, keep_hours or keep, not %q", bounded(string(policy)))
	case policy == EndKeepHours && (keepHours < 1 || keepHours > MaxKeepHours):
		return fmt.Errorf("schedule: a workspace is kept 1 to %d hours, not %d", MaxKeepHours, keepHours)
	case policy != EndKeepHours && keepHours != 0:
		return errors.New("schedule: keep hours are named only by the keep_hours policy")
	}

	return nil
}

// MaxPrompt bounds a schedule's prompt: it rides its run's launch into the guest's metadata
// beside every other key. MaxPromptEncoded bounds it as that metadata's JSON writes it,
// where "<", ">" and "&" take six bytes each, so a prompt of them still fits Firecracker's
// 51200-byte store beside the rest.
const (
	MaxPrompt        = 8 << 10
	MaxPromptEncoded = 16 << 10
)

// CheckPrompt says prompt is one a schedule keeps: not blank, UTF-8, at most MaxPrompt
// bytes, and printable but for newlines and tabs. Its words are never quoted.
func CheckPrompt(prompt string) error {
	switch {
	case strings.TrimSpace(prompt) == "":
		return errors.New("schedule: a schedule's prompt is required")
	case len(prompt) > MaxPrompt:
		return fmt.Errorf("schedule: a prompt is at most %d bytes, and this one is %d", MaxPrompt, len(prompt))
	case !utf8.ValidString(prompt):
		return errors.New("schedule: a prompt is UTF-8")
	}

	for _, r := range prompt {
		if r != '\n' && r != '\t' && !unicode.IsPrint(r) && !unicode.Is(unicode.Zs, r) {
			return fmt.Errorf("schedule: a prompt holds printable text, spaces, newlines and tabs, not %U", r)
		}
	}

	if encoded, err := json.Marshal(prompt); err != nil || len(encoded) > MaxPromptEncoded {
		return fmt.Errorf("schedule: a prompt is at most %d bytes as JSON writes it; this one has too many "+
			"characters JSON escapes", MaxPromptEncoded)
	}

	return nil
}

// MaxName bounds a schedule's name, so its runs' workspace names, the name and the slot,
// stay a DNS label with room for a suffix.
const MaxName = 40

// nameRule is a schedule's name: a lowercase DNS label of at most MaxName.
var nameRule = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// CheckName says name is a schedule's name: a lowercase DNS label of 1 to MaxName letters,
// digits and inner hyphens.
func CheckName(name string) error {
	if !nameRule.MatchString(name) {
		return fmt.Errorf("schedule: a schedule's name is a lowercase DNS label of 1 to %d letters, digits and "+
			"inner hyphens, and %q is not", MaxName, bounded(name))
	}

	// NEVER AN ID'S SHAPE, which the command line reads a schedule's id by.
	if idShape.MatchString(name) {
		return fmt.Errorf("schedule: a schedule's name is never 32 hexadecimal digits, a schedule's id's shape")
	}

	return nil
}

// idShape is a schedule's id: 32 lowercase hexadecimal digits.
var idShape = regexp.MustCompile(`^[0-9a-f]{32}$`)

// RunName is the workspace name of schedule's run for slot: the schedule's name and the
// slot's date and time in loc, "nightly-20261207-0900", and, past the first try, a suffix
// "-2", "-3" for a name already taken.
func RunName(schedule string, slot time.Time, loc *time.Location, try int) string {
	name := schedule + "-" + slot.In(loc).Format("20060102-1504")
	if try > 1 {
		name += "-" + strconv.Itoa(try)
	}

	return name
}

// MaxNameTries bounds the suffixes RunName tries before a run is failed.
const MaxNameTries = 20

// Quotas are what one owner's schedules may hold and start. Each is at least one.
type Quotas struct {
	// Schedules is how many schedules an owner may keep, a deleted one not counted.
	Schedules int
	// ConcurrentRuns is how many of an owner's runs may be open at once.
	ConcurrentRuns int
	// RunsPerDay is how many runs an owner's schedules may start in any day.
	RunsPerDay int
}

// The quotas by name, as a refusal names the one that refused.
const (
	QuotaSchedules      = "schedules"
	QuotaConcurrentRuns = "concurrent_runs"
	QuotaRunsPerDay     = "runs_per_day"
)

// Exceeded is a request an owner's quota refused: which quota, its limit, and for a rate
// how long until it would be admitted. The API answers it with 429 naming Which.
type Exceeded struct {
	Which string
	Limit int
	// RetryAfter is zero for a quota that frees only when something the owner holds ends.
	RetryAfter time.Duration
}

func (e *Exceeded) Error() string {
	switch e.Which {
	case QuotaSchedules:
		return "you keep " + strconv.Itoa(e.Limit) + " schedules, your quota; delete one first"
	case QuotaConcurrentRuns:
		return "you have " + strconv.Itoa(e.Limit) + " scheduled runs open at once, your quota"
	case QuotaRunsPerDay:
		return "your schedules started " + strconv.Itoa(e.Limit) + " runs in the last day, your quota"
	}

	return "your " + e.Which + " quota refused the request"
}

// Reason is the run reason e's quota refuses a run with.
func (e *Exceeded) Reason() Reason {
	if e.Which == QuotaRunsPerDay {
		return ReasonRunsPerDay
	}

	return ReasonConcurrentRuns
}

// day is the span RunsPerDay counts over.
const day = 24 * time.Hour

// AdmitSchedule is the rule a new schedule is admitted by: held is how many the owner keeps.
func (q Quotas) AdmitSchedule(held int) error {
	if held >= q.Schedules {
		return &Exceeded{Which: QuotaSchedules, Limit: q.Schedules}
	}

	return nil
}

// AdmitRun is the one rule a run is admitted by: open is how many of the owner's runs are
// open, and starts when each run the owner's schedules started in the day up to now
// started, in any order. Nil admits; an *Exceeded refuses, the concurrency quota asked
// first. Its caller is the firing, in the transaction that records the run.
func (q Quotas) AdmitRun(open int, starts []time.Time, now time.Time) error {
	if open >= q.ConcurrentRuns {
		return &Exceeded{Which: QuotaConcurrentRuns, Limit: q.ConcurrentRuns}
	}

	if q.RunsPerDay < 1 {
		return &Exceeded{Which: QuotaRunsPerDay, Limit: q.RunsPerDay}
	}

	if len(starts) < q.RunsPerDay {
		return nil
	}

	// THE START WHOSE LEAVING THE DAY ADMITS ONE MORE, as application.Quotas counts its
	// minute: after a lowered quota, more than it allows are in the day.
	sorted := slices.Clone(starts)
	slices.SortFunc(sorted, func(a, b time.Time) int { return a.Compare(b) })
	freeing := sorted[len(sorted)-q.RunsPerDay]

	return &Exceeded{Which: QuotaRunsPerDay, Limit: q.RunsPerDay,
		RetryAfter: max(freeing.Add(day).Sub(now), time.Second)}
}

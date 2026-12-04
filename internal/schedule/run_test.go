package schedule

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// A RUN IS ADMITTED BY ITS OWNER'S QUOTAS: the open runs asked first, then the day's starts,
// whose refusal says when the oldest start that counts leaves the day.
func TestARunIsAdmittedByItsOwnersQuotas(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	q := Quotas{Schedules: 10, ConcurrentRuns: 2, RunsPerDay: 3}

	starts := []time.Time{now.Add(-time.Hour), now.Add(-20 * time.Hour), now.Add(-2 * time.Hour)}

	if err := q.AdmitRun(1, starts[:2], now); err != nil {
		t.Errorf("a run within every quota was refused: %v", err)
	}

	var e *Exceeded

	if err := q.AdmitRun(2, nil, now); !errors.As(err, &e) || e.Which != QuotaConcurrentRuns ||
		e.Reason() != ReasonConcurrentRuns || e.RetryAfter != 0 {
		t.Errorf("a third open run answered %v, want the concurrency quota", err)
	}

	err := q.AdmitRun(0, starts, now)
	if !errors.As(err, &e) || e.Which != QuotaRunsPerDay || e.Reason() != ReasonRunsPerDay {
		t.Fatalf("a fourth start in the day answered %v, want the day's quota", err)
	}

	// THE OLDEST START, 20 HOURS AGO, LEAVES THE DAY IN FOUR.
	if e.RetryAfter != 4*time.Hour {
		t.Errorf("the day's quota frees in %v, want 4h", e.RetryAfter)
	}

	// A LOWERED QUOTA: five starts in the day against a quota of three, so the third oldest
	// (three hours ago) must leave, not merely the oldest (in an hour).
	lowered := []time.Time{now.Add(-time.Hour), now.Add(-2 * time.Hour), now.Add(-3 * time.Hour),
		now.Add(-23 * time.Hour), now.Add(-22 * time.Hour)}
	if err := q.AdmitRun(0, lowered, now); !errors.As(err, &e) || e.RetryAfter != 21*time.Hour {
		t.Errorf("after a lowered quota, answered %v (%v), want the third oldest's leaving in 21h", err,
			e.RetryAfter)
	}

	if err := (Quotas{ConcurrentRuns: 1}).AdmitRun(0, nil, now); !errors.As(err, &e) || e.Which != QuotaRunsPerDay {
		t.Errorf("a rate of none answered %v, want refused", err)
	}

	if err := q.AdmitSchedule(9); err != nil {
		t.Errorf("a tenth schedule was refused: %v", err)
	}

	if err := q.AdmitSchedule(10); !errors.As(err, &e) || e.Which != QuotaSchedules {
		t.Errorf("an eleventh schedule answered %v, want the schedules quota", err)
	}
}

// A PROMPT IS PRINTABLE TEXT WITHIN ITS BOUND, never blank.
func TestAPromptIsPrintableTextWithinItsBound(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		prompt string
		ok     bool
	}{
		"a line":                   {"Fix the flaky test in internal/alloc.", true},
		"lines, tabs, quotes":      {"Do this:\n\t1. \"quoted\" and 'single' $(not run)\n\t2. ünïcødé ✓", true},
		"a no-break space":         {"a b", true},
		"at its bound":             {strings.Repeat("a", MaxPrompt), true},
		"brackets JSON escapes":    {strings.Repeat("<", MaxPrompt), false},
		"blank":                    {" \n\t", false},
		"past its bound":           {strings.Repeat("a", MaxPrompt+1), false},
		"a carriage return":        {"a\r\nb", false},
		"an escape":                {"a\x1b[31mb", false},
		"a NUL":                    {"a\x00b", false},
		"not UTF-8":                {"a\xffb", false},
		"a right-to-left override": {"a" + string(rune(0x202e)) + "b", false},
	} {
		if err := CheckPrompt(c.prompt); (err == nil) != c.ok {
			t.Errorf("%s: CheckPrompt = %v, want ok %t", name, err, c.ok)
		}
	}
}

// A SCHEDULE'S NAME IS A SHORT DNS LABEL, SO ITS RUNS' WORKSPACE NAMES ARE LABELS TOO.
func TestARunsWorkspaceNameIsALabel(t *testing.T) {
	t.Parallel()

	for name, ok := range map[string]bool{"nightly": true, "a": true, "fix-tests-2": true,
		strings.Repeat("a", MaxName): true, strings.Repeat("a", MaxName+1): false, "Nightly": false,
		"-nightly": false, "nightly-": false, "night_ly": false, "": false,
		strings.Repeat("ab", 16): false, strings.Repeat("ab", 16) + "c": true} {
		if err := CheckName(name); (err == nil) != ok {
			t.Errorf("CheckName(%q) = %v, want ok %t", name, err, ok)
		}
	}

	la := zone(t, "America/Los_Angeles")
	slot := time.Date(2026, 12, 7, 17, 0, 0, 0, time.UTC)

	if got := RunName("nightly", slot, la, 1); got != "nightly-20261207-0900" {
		t.Errorf("RunName = %q, want the slot in the deployment's timezone", got)
	}

	if longest := RunName(strings.Repeat("a", MaxName), slot, la, MaxNameTries); len(longest) > 63 {
		t.Errorf("the longest run name is %d bytes, past a DNS label's 63", len(longest))
	}

	if got := RunName("nightly", slot, la, 3); got != "nightly-20261207-0900-3" {
		t.Errorf("a third try is %q", got)
	}
}

// A RUN'S END IS ONE A SCHEDULE MAY NAME.
func TestARunsEndIsOneAScheduleMayName(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		limit  time.Duration
		policy EndPolicy
		hours  int
		ok     bool
	}{
		"destroy after an hour": {time.Hour, EndDestroy, 0, true},
		"keep a day":            {time.Hour, EndKeepHours, 24, true},
		"keep":                  {MaxTimeLimit, EndKeep, 0, true},
		"too short":             {time.Minute, EndDestroy, 0, false},
		"too long":              {MaxTimeLimit + time.Minute, EndDestroy, 0, false},
		"keep no hours":         {time.Hour, EndKeepHours, 0, false},
		"keep past a week":      {time.Hour, EndKeepHours, MaxKeepHours + 1, false},
		"hours beside destroy":  {time.Hour, EndDestroy, 3, false},
		"an unknown policy":     {time.Hour, "archive", 0, false},
	} {
		if err := CheckEnd(c.limit, c.policy, c.hours); (err == nil) != c.ok {
			t.Errorf("%s: CheckEnd = %v, want ok %t", name, err, c.ok)
		}
	}

	for _, known := range []bool{PermissionDefault.Known(), PermissionAcceptEdits.Known(), PermissionBypass.Known(),
		AgentClaudeCode.Known(), OutcomeFinished.Known(), ReasonNoHome.Known(), ReasonAgentExited.Known()} {
		if !known {
			t.Error("a member of a closed set is not known")
		}
	}

	if PermissionMode("plan").Known() || Agent("codex").Known() || Outcome("done").Known() || Reason("x").Known() {
		t.Error("a word outside its closed set is known")
	}
}

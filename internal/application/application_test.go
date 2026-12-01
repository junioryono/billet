package application

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// EACH QUOTA REFUSES AT ITS LIMIT AND NOT BELOW, names itself, and the rate says
// how long until the oldest start leaves the minute.
func TestEachQuotaRefusesAtItsLimitAndSaysWhich(t *testing.T) {
	t.Parallel()

	q := Quotas{Contexts: 3, ConcurrentSessions: 2, SessionsPerMinute: 5}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	if err := q.AdmitSession(1, 4, now.Add(-30*time.Second), now); err != nil {
		t.Errorf("below both limits: %v", err)
	}

	var ex *Exceeded
	if err := q.AdmitSession(2, 0, time.Time{}, now); !errors.As(err, &ex) || ex.Which != QuotaConcurrentSessions ||
		ex.Limit != 2 || ex.RetryAfter != 0 {
		t.Errorf("at the concurrency limit: %#v", err)
	}

	// THE CONCURRENCY QUOTA IS ASKED FIRST: a session over both says it holds too
	// many, which no wait cures.
	if err := q.AdmitSession(2, 5, now.Add(-10*time.Second), now); !errors.As(err, &ex) ||
		ex.Which != QuotaConcurrentSessions {
		t.Errorf("over both: %#v", err)
	}

	if err := q.AdmitSession(0, 5, now.Add(-40*time.Second), now); !errors.As(err, &ex) ||
		ex.Which != QuotaSessionsPerMinute || ex.RetryAfter != 20*time.Second {
		t.Errorf("at the rate limit: %#v", err)
	}
	if err := q.AdmitSession(0, 5, now.Add(-2*time.Minute), now); !errors.As(err, &ex) || ex.RetryAfter != time.Second {
		t.Errorf("a stale oldest start waits %v, want a second at least", ex.RetryAfter)
	}

	if err := q.AdmitContext(2); err != nil {
		t.Errorf("below the context limit: %v", err)
	}
	if err := q.AdmitContext(3); !errors.As(err, &ex) || ex.Which != QuotaContexts || ex.Limit != 3 {
		t.Errorf("at the context limit: %#v", err)
	}
	if !strings.Contains(ex.Error(), "3 browser contexts") {
		t.Errorf("the refusal says %q", ex.Error())
	}
}

// QUOTAS ARE AT LEAST ONE AND WITHIN THE CEILING, each of them.
func TestQuotasAreWithinTheirCeiling(t *testing.T) {
	t.Parallel()

	ceiling := Quotas{Contexts: 10, ConcurrentSessions: 10, SessionsPerMinute: 10}
	if err := (Quotas{Contexts: 10, ConcurrentSessions: 1, SessionsPerMinute: 5}).Validate(ceiling); err != nil {
		t.Errorf("quotas within the ceiling: %v", err)
	}

	for name, q := range map[string]Quotas{
		"no contexts":       {Contexts: 0, ConcurrentSessions: 1, SessionsPerMinute: 1},
		"too many contexts": {Contexts: 11, ConcurrentSessions: 1, SessionsPerMinute: 1},
		"negative sessions": {Contexts: 1, ConcurrentSessions: -1, SessionsPerMinute: 1},
		"too many sessions": {Contexts: 1, ConcurrentSessions: 11, SessionsPerMinute: 1},
		"no rate":           {Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 0},
		"too fast":          {Contexts: 1, ConcurrentSessions: 1, SessionsPerMinute: 11},
	} {
		if err := q.Validate(ceiling); err == nil {
			t.Errorf("%s: %+v accepted", name, q)
		}
	}
}

// A NAME IS PRINTABLE, BOUNDED AND TRIMMED; a label may be empty.
func TestANameIsOneBilletKeeps(t *testing.T) {
	t.Parallel()

	for _, ok := range []string{"backend", "Production backend", "ünïcode-ok", strings.Repeat("a", 64)} {
		if err := CheckName(ok, true); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	if err := CheckName("", false); err != nil {
		t.Errorf("an empty label refused: %v", err)
	}
	for _, bad := range []string{"", " lead", "trail ", "new\nline", "tab\tin", "nul\x00", "\xff",
		strings.Repeat("a", 65), "bell\a"} {
		if err := CheckName(bad, true); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

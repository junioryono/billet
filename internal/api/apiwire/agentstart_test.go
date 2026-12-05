package apiwire

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A START IS FOLLOWED UNTIL ITS GUEST SAYS WHAT BECAME OF IT (#1462), every interval and no longer
// than its bound: a show of another start, of this one still starting, or a read its guest did not
// answer is waited past; a show that fails, or the bound passing, answers it still starting.
func TestAStartIsFollowedWithinItsBound(t *testing.T) {
	t.Parallel()

	const request = "5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e"

	shows := func(answers ...AgentState) func(context.Context) (*AgentState, bool) {
		return func(context.Context) (*AgentState, bool) {
			a := answers[0]
			if len(answers) > 1 {
				answers = answers[1:]
			}

			return &a, true
		}
	}
	read := func(request, outcome string) AgentState {
		return AgentState{Read: AgentRead, Session: "up", StartRequest: request, StartOutcome: outcome}
	}

	for name, tc := range map[string]struct {
		show    func(context.Context) (*AgentState, bool)
		outcome string
		took    time.Duration
		shown   bool
	}{
		"settled at once": {show: shows(read(request, AgentStartEnded)), outcome: AgentStartEnded, shown: true},
		"settled later": {show: shows(read(request, AgentStartStarting), read(strings.Repeat("ab", 16),
			AgentStartStarted), read(request, AgentStartNotStarted)), outcome: AgentStartNotStarted,
			took: 2 * time.Second, shown: true},
		"never settled": {show: shows(read(request, AgentStartStarting)), outcome: AgentStartStarting,
			took: 10 * time.Second, shown: true},
		"an unknown read": {show: shows(AgentState{Read: AgentUnknown, StartRequest: request,
			StartOutcome: AgentStartStarted}), outcome: AgentStartStarting, took: 10 * time.Second, shown: true},
		"a show that fails": {show: func(context.Context) (*AgentState, bool) { return nil, false },
			outcome: AgentStartStarting},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				begun := time.Now()

				outcome, agent := FollowStart(t.Context(), request, tc.show, 10*time.Second, time.Second)
				if outcome != tc.outcome || (agent != nil) != tc.shown {
					t.Fatalf("followed to %s, agent %+v; want %s", outcome, agent, tc.outcome)
				}

				if took := time.Since(begun); took != tc.took {
					t.Fatalf("followed for %v, want %v", took, tc.took)
				}
			})
		})
	}

	// NO START NAMED IS NONE SETTLED.
	if _, settled := StartOutcomeOf(&AgentState{Read: AgentRead, StartOutcome: AgentStartStarted}, ""); settled {
		t.Error("a start with no identity was judged settled")
	}
}

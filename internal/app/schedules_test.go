package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/schedulectl"
	"github.com/junioryono/billet/internal/workspace"
)

// THE SCHEDULE CONTROLLER IS GIVEN WHAT THE GUEST ANSWERED, ITS SESSION AMONG IT (#1391): an
// agent its supervisor is starting again or left exited is told as such, so a run is held or
// ended on it; only a read the guest answered is one, and a time that is no time is no read.
func TestAScheduledRunIsGivenItsAgentsSession(t *testing.T) {
	t.Parallel()

	at := "2026-12-04T09:00:00Z"
	when, err := time.Parse(time.RFC3339, at)
	if err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		read apiwire.AgentState
		want schedulectl.Agent
	}{
		"restarting": {read: apiwire.AgentState{Read: apiwire.AgentRead, Session: "restarting", State: "none",
			Exit: "crashed", Restarts: 2},
			want: schedulectl.Agent{Read: true, Session: "restarting", State: "none", Restarts: 2}},
		"up again": {read: apiwire.AgentState{Read: apiwire.AgentRead, Session: "up", State: "none", Restarts: 1},
			want: schedulectl.Agent{Read: true, Session: "up", State: "none", Restarts: 1}},
		"exited": {read: apiwire.AgentState{Read: apiwire.AgentRead, Session: "exited", State: "finished",
			Event: "Stop", At: at, Exit: "deliberate"},
			want: schedulectl.Agent{Read: true, Session: "exited", State: "finished", Event: "Stop", At: when}},
		"unread":         {read: apiwire.AgentState{Read: apiwire.AgentUnknown, Why: apiwire.AgentWhyBusy}},
		"a time not one": {read: apiwire.AgentState{Read: apiwire.AgentRead, Session: "up", State: "working", At: "noon"}},
		// #1464: A REPLACED ATTEMPT, A FINISH LATCHED BEFORE A RESTART, AND THE OWNER'S LAST START.
		"started again, its finish latched": {read: apiwire.AgentState{Read: apiwire.AgentRead, Session: "up",
			State: "none", Restarts: 1, Replaced: true, FinishedAttempt: strings.Repeat("4b", 16), FinishedAt: at,
			StartRequest: strings.Repeat("9c", 16), StartOutcome: "started"},
			want: schedulectl.Agent{Read: true, Session: "up", State: "none", Restarts: 1, Replaced: true,
				FinishedAttempt: strings.Repeat("4b", 16), FinishedAt: when, StartRequest: strings.Repeat("9c", 16),
				StartOutcome: "started"}},
		"a finish's time not one": {read: apiwire.AgentState{Read: apiwire.AgentRead, Session: "up", State: "none",
			FinishedAttempt: strings.Repeat("4b", 16), FinishedAt: "noon"}},
	} {
		got := scheduleAgents{read: func(context.Context, workspace.Workspace) apiwire.AgentState { return c.read }}.
			AgentState(t.Context(), workspace.Workspace{})
		if got != c.want {
			t.Errorf("%s: the controller was given %+v, want %+v", name, got, c.want)
		}
	}
}

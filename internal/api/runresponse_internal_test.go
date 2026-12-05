package api

import (
	"testing"
	"time"

	"github.com/junioryono/billet/internal/schedule"
)

// A RUN'S RESPONSE SAYS HOW ITS AGENT WAS STARTED AGAIN (#1464, #1462): the restarts its guest's
// supervisor counted and the starts its owner asked, as the run's record keeps them, and none of
// either for a run whose agent ran straight through.
func TestARunsResponseSaysItsAgentWasStartedAgain(t *testing.T) {
	t.Parallel()

	slot := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

	for _, c := range []struct{ restarts, ownerStarts int }{{}, {restarts: 2}, {ownerStarts: 1}, {3, 2}} {
		got := runResponse(&schedule.Run{ID: "r1", ScheduleID: "s1", Slot: slot, State: schedule.RunEnded,
			Outcome: schedule.OutcomeFinished, AgentRestarts: c.restarts, AgentOwnerStarts: c.ownerStarts})

		if got.AgentRestarts != c.restarts || got.AgentOwnerStarts != c.ownerStarts {
			t.Errorf("a run with %d restarts and %d owner's starts answers %d and %d", c.restarts, c.ownerStarts,
				got.AgentRestarts, got.AgentOwnerStarts)
		}
	}
}

package apiwire

import (
	"context"
	"errors"
	"time"
)

// settledStarts are the outcomes that end a start, its closed set but starting.
var settledStarts = map[string]bool{AgentStartStarted: true, AgentStartEnded: true, AgentStartNotStarted: true,
	AgentStartUnknown: true}

// StartOutcomeOf is what became of the owner's start request as agent shows it, and whether it
// is settled: only a read its guest answered naming that start says anything, and only an outcome
// of the closed set but starting settles it.
func StartOutcomeOf(agent *AgentState, request string) (string, bool) {
	if agent == nil || agent.Read != AgentRead || request == "" || agent.StartRequest != request {
		return "", false
	}

	return agent.StartOutcome, settledStarts[agent.StartOutcome]
}

// ErrStopFollowing is a show its follower may not go on asking (its person may no longer see the
// workspace): the follow ends at once, saying nothing of what it saw before.
var ErrStopFollowing = errors.New("apiwire: the workspace may no longer be shown")

// FollowStart asks show, every every for at most forAtMost and within ctx, what a workspace's
// agent shows, until it says what became of the start request: its outcome and the agent as
// shown then. Until a show says so it is starting, and the agent is nil, so nothing a follower
// was shown before is answered beside an outcome it did not settle: a show that fails is asked
// again within the bound; one that fails with ErrStopFollowing ends the follow with that error.
// ITS OWN BOUND PASSING IS STARTING, NO ERROR; ctx ending is ctx's error, its caller no longer
// asking (a grant ended among it). The one follow every reader of a start (MCP, billet ws) makes.
func FollowStart(ctx context.Context, request string, show func(context.Context) (*AgentState, error),
	forAtMost, every time.Duration,
) (string, *AgentState, error) {
	parent := ctx

	ctx, cancel := context.WithTimeout(ctx, forAtMost)
	defer cancel()

	tick := time.NewTicker(every)
	defer tick.Stop()

	for {
		agent, err := show(ctx)

		// A CALLER GONE WHILE IT WAS SHOWN IS ANSWERED NOTHING IT WAS SHOWN.
		if perr := parent.Err(); perr != nil && !errors.Is(err, ErrStopFollowing) {
			return AgentStartStarting, nil, perr
		}

		switch {
		case errors.Is(err, ErrStopFollowing):
			return AgentStartStarting, nil, err
		case err == nil:
			if outcome, settled := StartOutcomeOf(agent, request); settled {
				return outcome, agent, nil
			}

			// ANOTHER START RECORDED SINCE: its guest keeps the last alone, and what became of this
			// one can no longer be read.
			if agent != nil && agent.Read == AgentRead && agent.StartRequest != "" && agent.StartRequest != request {
				return AgentStartUnknown, nil, nil
			}
		}

		select {
		case <-ctx.Done():
			if err := parent.Err(); err != nil {
				return AgentStartStarting, nil, err
			}

			return AgentStartStarting, nil, nil
		case <-tick.C:
		}
	}
}

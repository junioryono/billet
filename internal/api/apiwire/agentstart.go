package apiwire

import (
	"context"
	"time"
)

// StartOutcomeOf is what became of the owner's start request as agent shows it, and whether it
// is settled: only a read its guest answered naming that start says anything, and a start still
// carried out is not settled.
func StartOutcomeOf(agent *AgentState, request string) (string, bool) {
	if agent == nil || agent.Read != AgentRead || request == "" || agent.StartRequest != request {
		return "", false
	}

	return agent.StartOutcome, agent.StartOutcome != AgentStartStarting
}

// FollowStart asks show, every every for at most forAtMost and within ctx, what a workspace's
// agent shows, until it says what became of the start request: its outcome and the agent as last
// shown. A show that fails, or the bound or ctx ending first, answers it starting, as nobody yet
// said otherwise. The one follow every reader of a start (MCP, billet ws) makes.
func FollowStart(ctx context.Context, request string, show func(context.Context) (*AgentState, bool),
	forAtMost, every time.Duration,
) (string, *AgentState) {
	ctx, cancel := context.WithTimeout(ctx, forAtMost)
	defer cancel()

	tick := time.NewTicker(every)
	defer tick.Stop()

	var last *AgentState

	for {
		agent, ok := show(ctx)
		if !ok {
			return AgentStartStarting, last
		}

		last = agent

		if outcome, settled := StartOutcomeOf(agent, request); settled {
			return outcome, agent
		}

		select {
		case <-ctx.Done():
			return AgentStartStarting, last
		case <-tick.C:
		}
	}
}

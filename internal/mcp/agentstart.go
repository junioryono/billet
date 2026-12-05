package mcp

import (
	"context"
	"net/http"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/webauth"
)

// AN OWNER'S START OF A WORKSPACE'S AGENT (#1462), as a tool: asked through WorkspaceOps, as the
// route is, and followed through the workspace's show until its guest says what became of it, or
// the tool's bound passes, so a caller gets a final answer where one comes in time.

type startAgentArgs struct {
	ID      string `json:"id" jsonschema:"the workspace's id, 32 lowercase hexadecimal digits"`
	Restart bool   `json:"restart,omitempty" jsonschema:"true ends the agent's session first, a hung agent's among them, and starts it again on the same conversation; without it, only an agent that has ended is started"`
}

// StartAgentResult is a start its workspace's guest accepted, and what became of it as the
// workspace's agent shows it once the tool stopped following it: outcome is started, ended (it
// ended as it started), not_started, unknown, or starting where the tool's bound passed first.
type StartAgentResult struct {
	apiwire.StartAgentResponse
	Outcome string              `json:"outcome"`
	Agent   *apiwire.AgentState `json:"agent,omitempty"`
}

// StartCallFor bounds the tool's call, from its start: a start takes up to two minutes in its
// guest, longer than a tool call's answer may take to be written (the edge's write timeout, a
// minute, counted from the request's start), so the call follows a start for what is left of
// this bound once its proofs and its ask are done, none where nothing is, and past it the caller
// reads the rest from get_workspace. internal/app holds it within the edge's write timeout.
const StartCallFor = 45 * time.Second

// startCallFor is StartCallFor, a test's to shorten.
var startCallFor = StartCallFor

// startNotFollowed answers a call whose caller stopped asking while its start was followed: the
// start was accepted, and its workspace's agent shows what became of it.
var startNotFollowed = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
	Message: "the workspace's agent's start was accepted, and this call ended before it said what became of it; " +
		"get_workspace's agent shows it"}

// startFollowEvery is how often the tool reads the workspace while it follows a start.
const startFollowEvery = 2 * time.Second

// startAgentTool is the tool.
func startAgentTool(ops *api.WorkspaceOps) tool {
	return add(sdk.Tool{Name: "start_workspace_agent", Description: "Start the coding agent of one of your " +
		"running workspaces, or one shared with you as a collaborator, again on its conversation, never with a " +
		"scheduled run's prompt again. Without restart only an agent that has ended is started; with restart a " +
		"running one's session is ended first (a hung agent's among them), though what it left running in the " +
		"background goes on. Refused while a start is under way, while its guest is starting it again after a " +
		"crash, or while it is settled for its VM's stop. Its guest carries the start out after it accepts it; " +
		"this follows it for what is left of its call's 45 seconds and says what became of it, and get_workspace's agent shows the " +
		"rest.",
		// A RESTART ENDS A RUNNING SESSION: one tool, said to be destructive for it.
		Annotations: &sdk.ToolAnnotations{Title: "Start a workspace's agent", DestructiveHint: boolPtr(true),
			OpenWorldHint: boolPtr(false)}},
		func(ctx context.Context, g *webauth.Grant, in startAgentArgs) (StartAgentResult, *api.Refusal) {
			deadline := time.Now().Add(startCallFor)

			started, refused := ops.StartAgent(ctx, g, in.ID, in.Restart)
			if refused != nil {
				return StartAgentResult{}, refused
			}

			// WHAT IS LEFT OF THE CALL'S BOUND, its proofs and its ask spent: none is a start not followed.
			left := time.Until(deadline)
			if left <= 0 {
				return StartAgentResult{StartAgentResponse: started, Outcome: apiwire.AgentStartStarting}, nil
			}

			// A SHOW REFUSED AS THE PERSON'S NO LONGER, OR NOT AUTHENTICATED, ends the follow and answers
			// that refusal, nothing it saw before; any other is asked again within the bound.
			var stopped *api.Refusal

			outcome, agent, err := apiwire.FollowStart(ctx, started.Request,
				func(ctx context.Context) (*apiwire.AgentState, error) {
					shown, refused := ops.Get(ctx, g, in.ID)

					switch {
					case refused == nil:
						return shown.Agent, nil
					case refused.Status == http.StatusNotFound || refused.Status == http.StatusForbidden ||
						refused.Status == http.StatusUnauthorized:
						stopped = refused

						return nil, apiwire.ErrStopFollowing
					default:
						return nil, refused
					}
				}, left, startFollowEvery)

			switch {
			case err != nil && stopped != nil:
				return StartAgentResult{}, stopped
			case err != nil:
				// ITS CALLER NO LONGER ASKS (its grant ended among it): nothing it saw is answered.
				return StartAgentResult{}, startNotFollowed
			}

			return StartAgentResult{StartAgentResponse: started, Outcome: outcome, Agent: agent}, nil
		})
}

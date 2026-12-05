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

// StartFollowFor is how long the tool follows a start: a start takes up to two minutes in its
// guest, longer than a tool call's answer may take to be written (the edge's write timeout, a
// minute, counted from the call's start, its proof and its ask among it), so the bound is half a
// minute and past it the caller reads the rest from get_workspace. internal/app holds it, with
// the ask's own bound, within the edge's write timeout.
const StartFollowFor = 30 * time.Second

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
		"this follows it for up to half a minute and says what became of it, and get_workspace's agent shows the " +
		"rest.",
		// A RESTART ENDS A RUNNING SESSION: one tool, said to be destructive for it.
		Annotations: &sdk.ToolAnnotations{Title: "Start a workspace's agent", DestructiveHint: boolPtr(true),
			OpenWorldHint: boolPtr(false)}},
		func(ctx context.Context, g *webauth.Grant, in startAgentArgs) (StartAgentResult, *api.Refusal) {
			started, refused := ops.StartAgent(ctx, g, in.ID, in.Restart)
			if refused != nil {
				return StartAgentResult{}, refused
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
				}, StartFollowFor, startFollowEvery)
			if err != nil && stopped != nil {
				return StartAgentResult{}, stopped
			}

			return StartAgentResult{StartAgentResponse: started, Outcome: outcome, Agent: agent}, nil
		})
}

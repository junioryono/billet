package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"

	"github.com/junioryono/billet/internal/api/apiwire"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
)

// AN OWNER'S START OF A WORKSPACE'S CODING AGENT (#1462): its owner, or a collaborator the owner
// shared it with, asks the agent started again on its conversation, or, with restart, a running
// one's session ended and started again. It is authorised as a terminal is (Attachable): the
// person proved again by GitHub's ids now, and anyone else answered as a workspace that does not
// exist; the backend proves the owner again before it asks the guest, as a terminal's does. The
// guest judges it at once and carries it out after its answer, so a start accepted is 202, and
// what became of it is the agent's state's to show.

// StartAgentRequest and StartAgentResponse are the route's bodies, apiwire's.
type (
	StartAgentRequest  = apiwire.StartAgentRequest
	StartAgentResponse = apiwire.StartAgentResponse
)

// AgentStartStarting is a start whose guest has not said what became of it, apiwire's.
const AgentStartStarting = apiwire.AgentStartStarting

// ErrStopFollowing ends a start's follow at once, apiwire's.
var ErrStopFollowing = apiwire.ErrStopFollowing

// FollowStart is apiwire's one follow of a start, for a reader that links the API alone.
func FollowStart(ctx context.Context, request string, show func(context.Context) (*AgentState, error),
	forAtMost, every time.Duration,
) (string, *AgentState, error) {
	return apiwire.FollowStart(ctx, request, show, forAtMost, every)
}

// AgentStarter is a backend that asks a running workspace's guest for its owner's start of its
// agent: ProveAgentStart proves the owner again by GitHub's ids (shared says a collaborator asked,
// who is told it is the owner GitHub refused), and StartAgent asks the guest, once, answering the
// identity it accepted the start under. Each error is a *Refusal it worded, or anything else,
// which is could-not-tell. A backend without it starts no agent.
type AgentStarter interface {
	ProveAgentStart(ctx context.Context, ws workspace.Workspace, shared bool) error
	StartAgent(ctx context.Context, ws workspace.Workspace, restart bool) (string, error)
}

// refuseAccessMoved is a start whose caller's access, or whose workspace's compute, changed while
// its owner was proved again: asked again, it is judged afresh.
var refuseAccessMoved = &Refusal{http.StatusConflict, CodeConflict,
	"the workspace, or your access to it, changed while its agent's start was asked; try again"}

// refuseNoAgentStart is a control plane whose backend starts no agent.
var refuseNoAgentStart = &Refusal{http.StatusNotImplemented, CodeNotOffered,
	"this control plane starts no workspace's agent"}

// StartAgent asks for the start of the agent of workspace id for the grant's person, as a
// terminal's open is authorised: their own, or one shared with them as a collaborator, running,
// and its owner proved again. WHAT LET THE PERSON IN IS READ AGAIN ONCE THE OWNER IS PROVED, and
// the guest is asked only while it is what it was (the person's basis and share, the workspace's
// compute) and the request and its grant still hold: a share revoked, or a workspace moved, while
// GitHub was asked starts nothing.
func (o *WorkspaceOps) StartAgent(ctx context.Context, g *webauth.Grant, id string, restart bool,
) (StartAgentResponse, *Refusal) {
	a, refused := o.Attachable(ctx, g, id)
	if refused != nil {
		return StartAgentResponse{}, refused
	}

	starter, ok := o.ws.(AgentStarter)
	if !ok {
		return StartAgentResponse{}, refuseNoAgentStart
	}

	// THE PROOF'S ANSWER IS KEPT UNTIL THE PERSON'S ACCESS IS READ AGAIN: a collaborator whose share
	// was revoked while GitHub was asked is told nothing of what GitHub said of the owner.
	proved := starter.ProveAgentStart(ctx, a.Workspace, !a.Owner())

	again, refused := o.attachable(ctx, g, id, proveCached)
	if refused != nil {
		return StartAgentResponse{}, refused
	}

	if again.Basis != a.Basis || again.Via != a.Via || again.Version != a.Version ||
		again.Workspace.CurrentCompute != a.Workspace.CurrentCompute {
		return StartAgentResponse{}, refuseAccessMoved
	}

	if !stillAuthorised(ctx, g, time.Now()) {
		return StartAgentResponse{}, afterRead(ctx, g, time.Now())
	}

	if proved != nil {
		return StartAgentResponse{}, asRefusal(proved)
	}

	request, err := starter.StartAgent(ctx, again.Workspace, restart)
	if err != nil {
		return StartAgentResponse{}, asRefusal(err)
	}

	return StartAgentResponse{Workspace: a.Workspace.ID, Restart: restart, Request: request}, nil
}

// startAgent is the route's handler: a body is optional, none at all being a start, and one given is
// one JSON object, read as strictly as every other route's, never null.
func (a *API) startAgent(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "the body could not be read whole"})

		return
	}

	var req StartAgentRequest

	if len(body) > 0 {
		if bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
			a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest,
				"the body is one JSON object, or none at all"})

			return
		}

		r.Body = io.NopCloser(bytes.NewReader(body))

		if refused := readBody(r, &req); refused != nil {
			a.writeRefusal(w, refused)

			return
		}
	}

	started, refused := a.workspaces.StartAgent(r.Context(), g, r.PathValue("id"), req.Restart)
	if refused != nil {
		a.writeRefusal(w, refused)

		return
	}

	WriteJSON(w, http.StatusAccepted, started)
}

package api

import (
	"bytes"
	"context"
	"io"
	"net/http"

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

// AgentStarter is a backend that asks a running workspace's guest for its owner's start of its
// agent: the owner proved again by GitHub's ids first (shared says a collaborator asked, who is
// told it is the owner GitHub refused), then the guest asked, once. It answers the identity the
// guest accepted the start under, or a *Refusal it worded, or anything else, which is
// could-not-tell. A backend without it starts no agent.
type AgentStarter interface {
	StartAgent(ctx context.Context, ws workspace.Workspace, shared, restart bool) (string, error)
}

// refuseNoAgentStart is a control plane whose backend starts no agent.
var refuseNoAgentStart = &Refusal{http.StatusNotImplemented, CodeNotOffered,
	"this control plane starts no workspace's agent"}

// StartAgent asks for the start of the agent of workspace id for the grant's person, as a
// terminal's open is authorised: their own, or one shared with them as a collaborator, running.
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

	request, err := starter.StartAgent(ctx, a.Workspace, !a.Owner(), restart)
	if err != nil {
		return StartAgentResponse{}, asRefusal(err)
	}

	return StartAgentResponse{Workspace: a.Workspace.ID, Restart: restart, Request: request}, nil
}

// startAgent is the route's handler: a body is optional, and one given is read as strictly as
// every other route's.
func (a *API) startAgent(w http.ResponseWriter, r *http.Request, g *webauth.Grant) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		a.writeRefusal(w, &Refusal{http.StatusBadRequest, CodeBadRequest, "the body could not be read whole"})

		return
	}

	var req StartAgentRequest

	if len(bytes.TrimSpace(body)) > 0 {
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

package app

import (
	"context"
	"errors"
	"net/http"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// edgeAttach is where the edge's attach opens a terminal (ADR-040): the API decides
// who may attach, the workspace controller's request side proves the owner again by
// GitHub's ids, and the stream is opened on the node's relay channel, bound to the
// workspace's compute by the binding the previews are bound by.
type edgeAttach struct {
	ops      *api.WorkspaceOps
	prover   ownerProver
	computes previewLedger
	plane    previewStreams
	bindings *edgePreviews
	// base is the edge's life, which every binding is made under.
	base context.Context //nolint:containedctx // the edge's own life, which every binding derives from
}

// ownerProver proves a workspace's owner still able to write (*workspacectl.Requests).
type ownerProver interface {
	ProveOwner(ctx context.Context, ws workspace.Workspace, what string) error
}

var (
	_ ownerProver       = (*workspacectl.Requests)(nil)
	_ edge.AttachSource = (*edgeAttach)(nil)
)

// The refusals attach answers with besides the API's own: billet's words, never
// GitHub's, the node's or the guest's.
var (
	refuseAttachNoProof = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this control plane cannot prove a workspace's owner, so it offers no terminal"}
	refuseAttachUnrecorded = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
		Message: "this workspace's owner was never recorded by GitHub's ids, so it has no terminal"}
	refuseAttachNotProved = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
		Message: "GitHub no longer lets you write to this workspace's repository"}
	refuseAttachUnproved = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "GitHub could not be asked just now; try again"}
	refuseAttachUnread = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "the workspace could not be read just now; try again"}
	refuseAttachNoTerminal = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this workspace's guest serves no terminal"}
	refuseAttachNotRunning = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "the workspace is not running"}
	refuseAttachUnreached = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "the workspace's node could not be reached just now; try again"}
)

// Open is a terminal of workspace id for g, once the API decided g may attach to it
// and the owner is proved again.
func (e *edgeAttach) Open(ctx context.Context, g *webauth.Grant, id string) (*edge.Attachment, *api.Refusal) {
	ws, refused := e.ops.Attachable(ctx, g, id)
	if refused != nil {
		return nil, refused
	}

	if refused := e.prove(ctx, ws); refused != nil {
		return nil, refused
	}

	compute, err := e.computes.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		return nil, refuseAttachUnread
	}

	// BOUND BEFORE IT IS OPENED, so a move while it opens ends it rather than leaving
	// it on the compute the workspace left.
	life, end := e.bindings.Bind(e.base, edge.PreviewTarget{Workspace: ws.ID, Compute: ws.CurrentCompute})

	stream, err := e.plane.OpenNodeStream(ctx, compute.Node, nodeapi.StreamOpen{
		Kind: nodeapi.StreamWorkspaceTerminal, Compute: ws.CurrentCompute,
	})
	if err != nil {
		end()

		return nil, attachStreamRefusal(err)
	}

	return &edge.Attachment{Stream: stream, Life: life, End: end}, nil
}

// Recheck asks again whether g may still attach to workspace id, its owner proved
// again: nil while it stands.
func (e *edgeAttach) Recheck(ctx context.Context, g *webauth.Grant, id string) *api.Refusal {
	ws, refused := e.ops.Attachable(ctx, g, id)
	if refused != nil {
		return refused
	}

	return e.prove(ctx, ws)
}

// prove asks GitHub, by ws's recorded ids, whether its owner may still write to it.
func (e *edgeAttach) prove(ctx context.Context, ws workspace.Workspace) *api.Refusal {
	err := e.prover.ProveOwner(ctx, ws, "attach to")

	switch {
	case err == nil:
		return nil
	case errors.Is(err, workspacectl.ErrNoWriteProof):
		return refuseAttachNoProof
	case errors.Is(err, workspacectl.ErrNotProved):
		return refuseAttachNotProved
	case errors.Is(err, alloc.ErrWorkspaceRefused):
		return refuseAttachUnrecorded
	default:
		return refuseAttachUnproved
	}
}

// attachStreamRefusal is the node's answer to a terminal's open, in billet's words: a
// guest or a node that serves none is not offered, a workspace that is not running says
// so, and anything else is could-not-tell.
func attachStreamRefusal(err error) *api.Refusal {
	switch {
	case errors.Is(err, nodeplane.ErrStreamNoListener), errors.Is(err, nodeplane.ErrStreamUnknownKind),
		errors.Is(err, nodeplane.ErrChannelTooOld):
		return refuseAttachNoTerminal
	case errors.Is(err, nodeplane.ErrStreamNotFound):
		return refuseAttachNotRunning
	default:
		return refuseAttachUnreached
	}
}

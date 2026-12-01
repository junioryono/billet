package app

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/github"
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
	refuseAttachNoWire = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this control plane serves no node wire, so it reaches no workspace's terminal"}
	refuseAttachNotCovered = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
		Message: "no workspaces App of this deployment reaches this workspace's repository"}
	refuseAttachMoved = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "the workspace moved while its terminal opened; try again"}
)

// attachOpenWait bounds how long a terminal may take to open on its node: a relay open
// waits for its answer as long as its context lives.
const attachOpenWait = 30 * time.Second

// Open is a terminal of workspace id for g, once the API decided g may attach to it
// and the owner is proved again.
func (e *edgeAttach) Open(ctx context.Context, g *webauth.Grant, id string) (*edge.Attachment, *api.Refusal) {
	ws, refused := e.ops.Attachable(ctx, g, id)
	if refused != nil {
		return nil, refused
	}

	// NO NODE WIRE, NO TERMINAL: said once the person is known to own a running
	// workspace, as the API says every other refusal.
	if e.plane == nil {
		return nil, refuseAttachNoWire
	}

	if refused := e.prove(ctx, ws); refused != nil {
		return nil, refused
	}

	compute, err := e.computes.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		return nil, refuseAttachUnread
	}

	// BOUND BEFORE IT IS OPENED, and the open ended by the binding's end as well as its own
	// bound, so a move while it opens never leaves a terminal on the compute the
	// workspace left.
	life, end := e.bindings.Bind(e.base, edge.PreviewTarget{Workspace: ws.ID, Compute: ws.CurrentCompute})

	open, cancel := context.WithTimeout(ctx, attachOpenWait)
	defer cancel()

	stopOpen := context.AfterFunc(life, cancel) //nolint:contextcheck // the binding is a second lifetime the open ends with, not its parent
	defer stopOpen()

	stream, err := e.plane.OpenNodeStream(open, compute.Node, nodeapi.StreamOpen{
		Kind: nodeapi.StreamWorkspaceTerminal, Compute: ws.CurrentCompute,
	})

	switch {
	case err == nil && life.Err() != nil:
		_ = stream.Close()

		end()

		return nil, refuseAttachMoved
	case err != nil:
		// ASKED BEFORE THE BINDING IS LET GO, which would end it too.
		moved := life.Err() != nil

		end()

		if moved {
			return nil, refuseAttachMoved
		}

		return nil, attachStreamRefusal(err)
	}

	// IN USE: a terminal is work in the workspace, as a preview's request is, so idle
	// warnings see it (and again at every recheck, below).
	e.bindings.Used(ctx, edge.PreviewTarget{Workspace: ws.ID, Compute: ws.CurrentCompute})

	return &edge.Attachment{Stream: stream, Life: life, End: end}, nil
}

// Recheck asks again whether g may still attach to workspace id, its owner proved
// again: nil while it stands.
func (e *edgeAttach) Recheck(ctx context.Context, g *webauth.Grant, id string) *api.Refusal {
	ws, refused := e.ops.Attachable(ctx, g, id)
	if refused != nil {
		return refused
	}

	if refused := e.prove(ctx, ws); refused != nil {
		return refused
	}

	if e.bindings != nil {
		e.bindings.Used(ctx, edge.PreviewTarget{Workspace: ws.ID, Compute: ws.CurrentCompute})
	}

	return nil
}

// prove asks GitHub, by ws's recorded ids, whether its owner may still write to it, and
// words its answer as a create's is (workspaceRefusal): GitHub's no, or no App that
// reaches the repository, is forbidden; GitHub not answering is could-not-tell.
func (e *edgeAttach) prove(ctx context.Context, ws workspace.Workspace) *api.Refusal {
	err := e.prover.ProveOwner(ctx, ws, "attach to")

	switch {
	case err == nil:
		return nil
	case errors.Is(err, workspacectl.ErrNoWriteProof):
		return refuseAttachNoProof
	case errors.Is(err, workspacectl.ErrNotProved) && errors.Is(err, github.ErrNoWriteAccess):
		return refuseAttachNotProved
	case errors.Is(err, workspacectl.ErrNotProved) && (errors.Is(err, github.ErrNotCovered) ||
		errors.Is(err, github.ErrOutsideTarget) || errors.Is(err, ErrNoWorkspacesApp)):
		return refuseAttachNotCovered
	case errors.Is(err, workspacectl.ErrNotProved):
		return refuseAttachUnproved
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

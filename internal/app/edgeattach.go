package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/edge"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/relay/mux"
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
	refuseAttachOwnerNotProved = &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden,
		Message: "GitHub no longer lets this workspace's owner write to its repository, so it gives nobody a terminal"}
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

// attachWhyWait bounds the read that says why a terminal's binding ended while it opened.
const attachWhyWait = 5 * time.Second

// Open is a terminal of workspace id for g, once the API decided g may attach to it
// (its owner, or a collaborator GitHub says again may write its repository, #1322) and
// the owner is proved again, whoever attaches: a terminal reaches what the owner's
// credentials reach.
func (e *edgeAttach) Open(ctx context.Context, g *webauth.Grant, id string) (*edge.Attachment, *api.Refusal) {
	access, refused := e.ops.Attachable(ctx, g, id)
	if refused != nil {
		return nil, refused
	}

	ws := access.Workspace

	// NO NODE WIRE, NO TERMINAL: said once the person is known to own a running
	// workspace, as the API says every other refusal.
	if e.plane == nil {
		return nil, refuseAttachNoWire
	}

	if refused := e.prove(ctx, ws, !access.Owner()); refused != nil {
		return nil, refused
	}

	compute, err := e.computes.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		return nil, refuseAttachUnread
	}

	// BOUND BEFORE IT IS OPENED, and the open ended by the binding's end as well as its own
	// bound, so a move while it opens never leaves a terminal on the compute the
	// workspace left.
	life, end := e.bindings.Bind(e.base, edge.PreviewTarget{Workspace: ws.ID, Compute: ws.CurrentCompute,
		Person: access.Person, Basis: access.Basis, ShareVia: string(access.Via), ShareVersion: access.Version,
		ProvedWriter: access.ProvedWriter, Attach: true})

	open, cancel := context.WithTimeout(ctx, attachOpenWait)
	defer cancel()

	stopOpen := context.AfterFunc(life, cancel) //nolint:contextcheck // the binding is a second lifetime the open ends with, not its parent
	defer stopOpen()

	stream, err := e.plane.OpenNodeStream(open, compute.Node, nodeapi.StreamOpen{
		Kind: nodeapi.StreamWorkspaceTerminal, Compute: ws.CurrentCompute,
	})

	if err != nil {
		// ASKED BEFORE THE BINDING IS LET GO, which would end it too: an open its binding
		// ended is answered for why the binding ended.
		ended := life.Err() != nil

		end()

		if ended {
			return nil, e.whyMoved(ctx, g, id, ws.CurrentCompute)
		}

		return nil, attachStreamRefusal(err)
	}

	abort := abortOf(stream)

	// ONE THAT OPENED LATE, or across a stop the binding has not seen yet, is no
	// terminal: the workspace is read again within the open's own bound, and must still
	// run on the compute it opened on, with its binding standing and its bound unspent
	// once the read has answered.
	refused = e.stillOn(open, g, id, ws.CurrentCompute)

	switch {
	case life.Err() != nil:
		abort()
		end()

		return nil, e.whyMoved(ctx, g, id, ws.CurrentCompute)
	case open.Err() != nil:
		abort()
		end()

		return nil, refuseAttachUnreached
	case refused != nil:
		abort()
		end()

		return nil, refused
	}

	// IN USE: a terminal is work in the workspace, as a preview's request is, so idle
	// warnings see it (and again at every recheck, below).
	e.bindings.Used(ctx, edge.PreviewTarget{Workspace: ws.ID, Compute: ws.CurrentCompute})

	return &edge.Attachment{Stream: stream, Life: life, End: end, Abort: abort, Shared: !access.Owner()}, nil
}

// stillOn is nil when workspace id still runs on compute for g, read again from the
// ledger, a collaborator's proof taken from the one the open just made; otherwise the
// refusal that says why not.
func (e *edgeAttach) stillOn(ctx context.Context, g *webauth.Grant, id, compute string) *api.Refusal {
	access, refused := e.ops.Access(ctx, g, id, workspace.ActionAttach)
	ws := access.Workspace

	switch {
	case refused != nil:
		return refused
	case ws.State != workspace.StateRunning || ws.CurrentCompute == "":
		return refuseAttachNotRunning
	case ws.CurrentCompute != compute:
		return refuseAttachMoved
	default:
		return nil
	}
}

// whyMoved is the refusal for an open whose binding ended: the ledger's own answer when it
// has one (could-not-tell included), and moved otherwise.
func (e *edgeAttach) whyMoved(ctx context.Context, g *webauth.Grant, id, compute string) *api.Refusal {
	why, cancel := context.WithTimeout(ctx, attachWhyWait)
	defer cancel()

	if refused := e.stillOn(why, g, id, compute); refused != nil {
		return refused
	}

	return refuseAttachMoved
}

// abortOf is what ends stream at once, its pending input with it: a relay stream's reset as
// lost, where a normal close would let the node deliver what was queued first.
func abortOf(stream io.ReadWriteCloser) func() {
	return func() {
		if r, ok := stream.(interface{ Reset(code byte) }); ok {
			r.Reset(mux.ResetLost)

			return
		}

		_ = stream.Close()
	}
}

// Recheck asks again whether g may still attach to workspace id, its owner proved
// again: nil while it stands.
func (e *edgeAttach) Recheck(ctx context.Context, g *webauth.Grant, id string) *api.Refusal {
	access, refused := e.ops.AttachableAgain(ctx, g, id)
	if refused != nil {
		return refused
	}

	ws := access.Workspace

	if refused := e.prove(ctx, ws, !access.Owner()); refused != nil {
		return refused
	}

	if e.bindings != nil {
		e.bindings.Used(ctx, edge.PreviewTarget{Workspace: ws.ID, Compute: ws.CurrentCompute})
	}

	return nil
}

// prove asks GitHub, by ws's recorded ids, whether its owner may still write to it, and
// words its answer as a create's is (workspaceRefusal): GitHub's no, or no App that
// reaches the repository, is forbidden; GitHub not answering is could-not-tell. shared
// says a collaborator asked (#1322), who is told it is the owner GitHub refused.
func (e *edgeAttach) prove(ctx context.Context, ws workspace.Workspace, shared bool) *api.Refusal {
	return proveOwner(ctx, e.prover, ws, shared, "attach to", attachOwnerRefusals)
}

// ownerRefusals are the words a proof of an owner is refused in that name what it would have
// given: a terminal, or an agent's start (#1462).
type ownerRefusals struct {
	noProof, unrecorded, ownerNotProved *api.Refusal
}

var attachOwnerRefusals = ownerRefusals{noProof: refuseAttachNoProof, unrecorded: refuseAttachUnrecorded,
	ownerNotProved: refuseAttachOwnerNotProved}

// proveOwner asks GitHub through prover, by ws's recorded ids, whether its owner may still write
// to it, for what, and words its answer with words: one decision for every act that reaches
// what the owner's credentials reach.
func proveOwner(ctx context.Context, prover ownerProver, ws workspace.Workspace, shared bool, what string,
	words ownerRefusals,
) *api.Refusal {
	err := prover.ProveOwner(ctx, ws, what)

	switch {
	case err == nil:
		return nil
	case errors.Is(err, workspacectl.ErrNoWriteProof):
		return words.noProof
	case errors.Is(err, ErrWorkspacesAppAmbiguous):
		// WHICH APP TO ASK IS THE CONFIGURATION'S AMBIGUITY, which says nothing of the owner.
		return refuseAttachUnproved
	case errors.Is(err, workspacectl.ErrNotProved) && errors.Is(err, github.ErrNoWriteAccess) && shared:
		return words.ownerNotProved
	case errors.Is(err, workspacectl.ErrNotProved) && errors.Is(err, github.ErrNoWriteAccess):
		return refuseAttachNotProved
	case errors.Is(err, workspacectl.ErrNotProved) && (errors.Is(err, github.ErrNotCovered) ||
		errors.Is(err, github.ErrOutsideTarget) || errors.Is(err, ErrNoWorkspacesApp)):
		return refuseAttachNotCovered
	case errors.Is(err, workspacectl.ErrNotProved):
		return refuseAttachUnproved
	case errors.Is(err, alloc.ErrWorkspaceRefused):
		return words.unrecorded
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

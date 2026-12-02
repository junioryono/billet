package app

import (
	"context"
	"errors"
	"time"

	"github.com/junioryono/billet/internal/api"
	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

// checkoutReader asks a running workspace's guest, over its node's relay channel, what its
// checkout holds that is nowhere else (#1039): the read a removal without discard is
// refused or recorded on. The node asks for a report alone, which changes nothing; what
// comes back is the guest's claim, read here strictly and bounded, and shown only as its.
// The removal it allows is carried out later only on a second report, under a freeze.
type checkoutReader struct {
	computes checkoutComputes
	plane    previewStreams
	// wait bounds one read, checkoutReadWait when zero; a test shortens it.
	wait time.Duration
}

// checkoutComputes is what a checkout's read needs of the ledger (*alloc.Allocator).
type checkoutComputes interface {
	WorkspaceCompute(ctx context.Context, id string) (workspace.Compute, error)
}

// checkoutReadWait bounds one read of a checkout: the relay's open and the guest's answer,
// which its own bound limits.
const checkoutReadWait = guestcheckout.AnswerBound + 5*time.Second

// read is what ws's checkout holds, as its guest reports it, or why it could not be read.
func (r *checkoutReader) read(ctx context.Context, ws workspace.Workspace) (api.Checkout, error) {
	if ws.State != workspace.StateRunning || ws.CurrentCompute == "" {
		return api.Checkout{}, &api.CheckoutUnread{Why: "it is " + ws.ShownState() + ", so its guest cannot be " +
			"asked; resume it first"}
	}

	cmp, err := r.computes.WorkspaceCompute(ctx, ws.CurrentCompute)
	if err != nil {
		return api.Checkout{}, err
	}

	wait := r.wait
	if wait <= 0 {
		wait = checkoutReadWait
	}

	read, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	stream, err := r.plane.OpenNodeStream(read, cmp.Node, nodeapi.StreamOpen{Kind: nodeapi.StreamWorkspaceCheckout,
		Compute: cmp.ID})
	if err != nil {
		return api.Checkout{}, checkoutStreamUnread(err)
	}
	defer stream.Close()

	// THE READ ENDS WITH ITS BOUND, whatever the guest does: the stream is closed under it.
	stop := context.AfterFunc(read, func() { _ = stream.Close() })
	defer stop()

	rep, err := guestcheckout.ReadReport(stream)
	if err != nil {
		return api.Checkout{}, &api.CheckoutUnread{Why: "its guest's answer could not be read"}
	}

	switch rep.State {
	case guestcheckout.Saved:
		return api.Checkout{Branch: rep.Branch}, nil
	case guestcheckout.Unsaved:
		return api.Checkout{Uncommitted: rep.Uncommitted, UncommittedMore: rep.UncommittedMore,
			Unpushed: rep.Unpushed, UnpushedMore: rep.UnpushedMore, Branch: rep.Branch}, nil
	default:
		return api.Checkout{}, &api.CheckoutUnread{Why: unreadWords(rep.Why)}
	}
}

// checkoutStreamUnread is a relay open's refusal as the owner is told it, in billet's words.
func checkoutStreamUnread(err error) error {
	switch {
	case errors.Is(err, nodeplane.ErrStreamUnknownKind), errors.Is(err, nodeplane.ErrChannelTooOld):
		return &api.CheckoutUnread{Why: "its node's billet cannot read a checkout; an operator upgrades the node"}
	case errors.Is(err, nodeplane.ErrStreamNoListener):
		return &api.CheckoutUnread{Why: "its guest serves no checkout reader: it is still starting, or its golden " +
			"predates the reader and is rebuilt"}
	case errors.Is(err, nodeplane.ErrStreamNotRunning):
		return &api.CheckoutUnread{Why: "its guest is still starting"}
	default:
		return &api.CheckoutUnread{Why: "its node could not be reached just now"}
	}
}

// unreadWords is a guest's closed reason as the owner is told it.
func unreadWords(why string) string {
	switch why {
	case guestcheckout.WhyNoCheckout:
		return "its guest has no checkout mounted"
	case guestcheckout.WhySubmodules:
		return "its repository holds submodules, whose checkouts billet does not read"
	case guestcheckout.WhyBusy:
		return "its checkout is being read for a removal just now"
	case guestcheckout.WhyOwner:
		return "its checkout is not owned by the account its guest reads it as"
	case guestcheckout.WhyLayout:
		return "its repository is laid out in a way billet does not judge: a linked worktree, configuration " +
			"included from elsewhere, a rewritten URL, or remotes whose tracking refs could be one another's"
	case guestcheckout.WhyHidden:
		return "its repository marks files git is told not to look at (assume-unchanged or skip-worktree)"
	default:
		return "its guest could not tell"
	}
}

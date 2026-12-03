package firecracker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/provider"
)

// A workspace's owner's home, settled by its guest before its VMM is stopped (#1316). The
// guest's checkout service answers the words (guestcheckout.RequestSettle and the rest);
// this asks them, one a connection, bounded, and reads the answer with the reader every
// report is held to.

var _ provider.HomeSettler = (*Provider)(nil)

// settleMargin is what an asker waits past the guest's own bound for its answer.
const settleMargin = 3 * time.Second

// SettleHome asks instance's guest to end its coding agent and write back its home and its
// checkout.
func (p *Provider) SettleHome(ctx context.Context, instance string) error {
	return p.askHome(ctx, instance, guestcheckout.RequestSettle, guestcheckout.Settled,
		guestcheckout.SettleBound+settleMargin)
}

// SyncHome asks instance's guest to write back its home and its checkout, ending nothing.
func (p *Provider) SyncHome(ctx context.Context, instance string) error {
	return p.askHome(ctx, instance, guestcheckout.RequestSync, guestcheckout.Synced,
		guestcheckout.SyncBound+settleMargin)
}

// ResumeAgent asks instance's guest to start its coding agent again.
func (p *Provider) ResumeAgent(ctx context.Context, instance string) error {
	return p.askHome(ctx, instance, guestcheckout.RequestResumeAgent, guestcheckout.Restarted,
		guestcheckout.AgentStartBound+settleMargin)
}

// askHome asks instance's guest one word, within bound, and answers nil only on want.
func (p *Provider) askHome(ctx context.Context, instance, request string, want guestcheckout.State,
	bound time.Duration,
) error {
	unanswered := func(err error) error {
		return &provider.HomeUnsettled{Why: provider.UnsettledUnanswered, Err: err}
	}

	j, err := p.jailOf(instance)
	if err != nil {
		return unanswered(err)
	}

	res, err := resourcesOf(j)
	if err != nil {
		return unanswered(fmt.Errorf("firecracker: read what %s was allocated: %w", instance, err))
	}

	if res.Workspace == nil || res.Browser != "" {
		return unanswered(fmt.Errorf("firecracker: %w: %s", provider.ErrNotWorkspace, instance))
	}

	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	stream, err := p.dialCheckout(ctx, j, res)
	if err != nil {
		return unanswered(err)
	}
	defer func() { _ = stream.Close() }()

	// ONE BOUND, THE ASK'S, from before the dial: a slow dial gives the guest no second one,
	// and the caller's end closes the stream whatever it waits on.
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()

	if deadline, ok := ctx.Deadline(); ok {
		if d, ok := stream.(interface{ SetDeadline(t time.Time) error }); ok {
			if err := d.SetDeadline(deadline); err != nil {
				return unanswered(fmt.Errorf("firecracker: %s: bound its answer: %w", instance, err))
			}
		}
	}

	rep, err := guestcheckout.Ask(stream, request)

	switch {
	case err != nil:
		return unanswered(fmt.Errorf("firecracker: %s: %w", instance, err))
	case rep.State == want:
		return nil
	case rep.State == guestcheckout.Unread && rep.Why == guestcheckout.WhyRequest:
		// A GUEST THAT DOES NOT KNOW THE WORD is one whose image predates it.
		return &provider.HomeUnsettled{Why: provider.UnsettledTooOld}
	case rep.State == guestcheckout.Unsettled:
		return &provider.HomeUnsettled{Why: unsettledWhy(rep.Why)}
	default:
		return unanswered(errors.New("firecracker: its guest answered another state"))
	}
}

// unsettledWhy is the provider's word for the guest's reason, both closed sets.
func unsettledWhy(why string) string {
	switch why {
	case guestcheckout.WhyAgent:
		return provider.UnsettledAgent
	case guestcheckout.WhySync:
		return provider.UnsettledSync
	case guestcheckout.WhyNoAgent:
		return provider.UnsettledNoAgent
	default:
		return provider.UnsettledUnanswered
	}
}

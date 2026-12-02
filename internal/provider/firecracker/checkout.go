package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/provider"
)

// A workspace's checkout, as its guest reports it (#1039). The guest's checkout service
// listens on vsock guestcheckout.Port; no stream a node relays reaches it but through
// OpenCheckoutReport, which asks only for a report, so the freeze is the provider's own.

var _ provider.CheckoutKeeper = (*Provider)(nil)

// OpenCheckoutReport asks instance's guest what its checkout holds, and answers the
// connection its answer comes on, unread.
func (p *Provider) OpenCheckoutReport(ctx context.Context, instance string) (io.ReadWriteCloser, error) {
	j, err := p.jailOf(instance)
	if err != nil {
		return nil, err
	}

	res, err := resourcesOf(j)
	if err != nil {
		return nil, fmt.Errorf("firecracker: read what %s was allocated: %w", instance, err)
	}

	if res.Workspace == nil || res.Browser != "" {
		return nil, fmt.Errorf("firecracker: %w: %s", provider.ErrNotWorkspace, instance)
	}

	stream, err := p.dialCheckout(ctx, j, res)
	if err != nil {
		return nil, err
	}

	if _, err := io.WriteString(stream, guestcheckout.RequestReport+"\n"); err != nil {
		return nil, errors.Join(fmt.Errorf("firecracker: ask %s for its checkout: %w", instance, err), stream.Close())
	}

	return stream, nil
}

// DestroySaved stops instance's VMM only once its guest, every write to its checkout held,
// reports the checkout saved, signalled while the guest still holds them.
//
// THE FREEZE AND THE KILL ARE ONE ACT, under the lease's lock that every teardown of this
// jail takes: the guard, run once the jail is proved this deployment's and before the VMM
// is signalled, asks the guest to freeze and report, and keeps the connection, which is
// the freeze, open until the teardown returns; the VMM is signalled only before
// guestcheckout.StopWithin has passed since the freeze was asked, which is before the guest
// lets go on its own. A teardown that does not reach the guard (no jail, or one this
// deployment may not end) is unread, never a stop: no checkout was read.
func (p *Provider) DestroySaved(ctx context.Context, instance string) (provider.Teardown, error) {
	var held io.Closer

	defer func() {
		if held != nil {
			_ = held.Close()
		}
	}()

	guarded := false

	var sent, answered time.Time

	err := p.destroyGuardedBy(ctx, instance, func(j jail) (time.Time, error) {
		guarded = true

		stream, asked, err := p.askFrozen(ctx, j)
		if err != nil {
			return time.Time{}, err
		}

		sent, answered = asked, time.Now()

		// LATE IS UNREAD: the guest lets go of its freeze FreezeBound after it froze, and a
		// signal sent after that could follow a write.
		within := p.checkoutStopWithin
		if within <= 0 {
			within = guestcheckout.StopWithin
		}

		signalBy := sent.Add(within)
		if !time.Now().Before(signalBy) {
			return time.Time{}, errors.Join(fmt.Errorf("firecracker: %s: %w: its guest answered too late to be "+
				"signalled while its checkout was held", j.id, provider.ErrCheckoutUnread), stream.Close())
		}

		held = stream

		return signalBy, nil
	})

	switch {
	case err != nil:
		return provider.TeardownRequested, err
	case !guarded:
		return provider.TeardownRequested, fmt.Errorf("firecracker: %s: %w: no microVM of this deployment's was "+
			"there to ask", instance, provider.ErrCheckoutUnread)
	default:
		// HOW LONG THE CHECKOUT WAS FROZEN BEFORE ITS VMM WAS GONE, the measurement the
		// freeze's bounds are sized from.
		p.log.Info("stopped a workspace's VMM on its saved checkout", "instance", instance,
			"answered_after", answered.Sub(sent).Round(time.Millisecond),
			"stopped_after", time.Since(sent).Round(time.Millisecond))

		return provider.TeardownStopped, nil
	}
}

// askFrozen asks j's guest to freeze its checkout and report it, and answers the
// connection that holds the freeze when the report is saved, with when the freeze was
// asked. Anything else is answered as ErrCheckoutUnsaved or ErrCheckoutUnread, its
// connection closed, which lets the guest's writes go.
func (p *Provider) askFrozen(ctx context.Context, j jail) (io.ReadWriteCloser, time.Time, error) {
	res, err := resourcesOf(j)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("firecracker: %s: %w: read what it was allocated: %w", j.id,
			provider.ErrCheckoutUnread, err)
	}

	if res.Workspace == nil || res.Browser != "" {
		return nil, time.Time{}, fmt.Errorf("firecracker: %s: %w: it is no workspace's microVM", j.id,
			provider.ErrCheckoutUnread)
	}

	dial, cancel := context.WithTimeout(ctx, guestcheckout.AnswerBound)
	defer cancel()

	stream, err := p.dialCheckout(dial, j, res)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("firecracker: %s: %w: %w", j.id, provider.ErrCheckoutUnread, err)
	}

	sent := time.Now()

	if d, ok := stream.(interface{ SetDeadline(t time.Time) error }); ok {
		if err := d.SetDeadline(sent.Add(guestcheckout.AnswerBound)); err != nil {
			return nil, time.Time{}, errors.Join(fmt.Errorf("firecracker: %s: %w: bound its answer: %w", j.id,
				provider.ErrCheckoutUnread, err), stream.Close())
		}
	}

	rep, err := guestcheckout.Ask(stream, guestcheckout.RequestFreeze)

	switch {
	case err != nil:
		return nil, time.Time{}, errors.Join(fmt.Errorf("firecracker: %s: %w: %w", j.id, provider.ErrCheckoutUnread,
			err), stream.Close())
	case rep.State == guestcheckout.Unsaved:
		return nil, time.Time{}, errors.Join(fmt.Errorf("firecracker: %s: %w", j.id, provider.ErrCheckoutUnsaved),
			stream.Close())
	case rep.State != guestcheckout.Saved:
		return nil, time.Time{}, errors.Join(fmt.Errorf("firecracker: %s: %w: its guest could not tell (%s)", j.id,
			provider.ErrCheckoutUnread, rep.Why), stream.Close())
	}

	return stream, sent, nil
}

// dialCheckout reaches the checkout service in j's guest: only a workspace's fork recorded
// proved unique and released, whose service is its own.
func (p *Provider) dialCheckout(ctx context.Context, j jail, res resources) (io.ReadWriteCloser, error) {
	if err := reachable(res, guestcheckout.Port); err != nil {
		return nil, fmt.Errorf("firecracker: %s: %w", j.id, err)
	}

	if p.checkoutDialer != nil {
		return p.checkoutDialer(ctx, j.id)
	}

	return p.dialJail(ctx, j, res, guestcheckout.Port)
}

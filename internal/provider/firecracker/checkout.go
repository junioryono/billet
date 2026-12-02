package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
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
// reports the checkout saved, and the VMM is paused while the guest still holds them.
//
// THE FREEZE AND THE KILL ARE ONE ACT, under the lease's lock that every teardown of this
// jail takes. The guard, run once the jail is proved this deployment's and before the VMM
// is signalled, asks the guest to freeze and report and keeps the connection, which is the
// freeze; on "saved" it pauses the VMM, after which nothing in the guest runs, so nothing
// can thaw or write. Only then is the freeze proved to have held to the pause: the pause
// answered before guestcheckout.StopWithin had passed since the freeze was asked (the
// guest's own bound ends later), and the guest had not closed the connection, which it
// does before every thaw. A pause that fails, or a freeze not proved held, resumes the VMM
// and lets the guest go, and is unread, never a stop.
//
// A STOP THAT WAS PROVED IS NOT ASKED OF THE GUEST AGAIN: the jail is marked once the pause
// is proved, before the VMM is signalled, so a teardown whose kill landed and whose
// cleanup failed is finished, asked again, by a plain teardown of a VMM that ran nothing
// after its checkout was proved saved. A teardown that does not reach the guard (no jail,
// or one this deployment may not end) is unread, never a stop: no checkout was read.
func (p *Provider) DestroySaved(ctx context.Context, instance string) (provider.Teardown, error) {
	if p.savedStopMarked(instance) {
		if err := p.destroy(ctx, instance); err != nil {
			return provider.TeardownRequested, err
		}

		return provider.TeardownStopped, nil
	}

	var held io.Closer

	defer func() {
		if held != nil {
			if err := held.Close(); err != nil {
				p.log.Debug("could not close a checkout's freeze", "instance", instance, "error", err)
			}
		}
	}()

	var (
		guarded, stopped bool
		resume           func()
		sent, paused     time.Time
	)

	err := p.destroyGuardedBy(ctx, instance, func(j jail) (func(), error) {
		guarded = true

		stream, asked, err := p.askFrozen(ctx, j)
		if err != nil {
			return nil, err
		}

		sent, held = asked, stream

		undo, err := p.pauseHeld(ctx, j, stream, sent)
		if undo != nil {
			resume = undo
		}

		if err != nil {
			return nil, err
		}

		paused = time.Now()

		return func() { stopped = true }, nil
	})

	switch {
	case err == nil && guarded:
		// HOW LONG THE CHECKOUT WAS FROZEN BEFORE ITS VMM WAS PAUSED, and before it was gone,
		// the measurements the freeze's bounds are sized from.
		p.log.Info("stopped a workspace's VMM on its saved checkout", "instance", instance,
			"paused_after", paused.Sub(sent).Round(time.Millisecond),
			"stopped_after", time.Since(sent).Round(time.Millisecond))

		return provider.TeardownStopped, nil
	case err == nil:
		return provider.TeardownRequested, fmt.Errorf("firecracker: %s: %w: no microVM of this deployment's was "+
			"there to ask", instance, provider.ErrCheckoutUnread)
	case !stopped && resume != nil:
		// A VMM PAUSED AND NOT STOPPED RUNS ON, its guest let go as the connection closes.
		resume()
	}

	return provider.TeardownRequested, err
}

// pauseHeld pauses j's VMM, whose guest answered saved under the freeze stream holds, and
// proves the freeze held to the pause, marking the jail once it has. It answers what
// resumes the VMM and clears the mark, once the VMM may be paused; any error is unread.
func (p *Provider) pauseHeld(ctx context.Context, j jail, stream io.Reader, sent time.Time) (func(), error) {
	res, err := resourcesOf(j)
	if err != nil {
		return nil, fmt.Errorf("firecracker: %s: %w: read what it was allocated: %w", j.id,
			provider.ErrCheckoutUnread, err)
	}

	api := p.apiAs(j.socket(), res.UID)

	// A PAUSE THAT MAY HAVE LANDED IS UNDONE: an error from the VMM says nothing of whether
	// it paused.
	resume := func() {
		if err := os.Remove(filepath.Join(j.dir(), savedStopFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			p.log.Error("could not clear a removal's mark; its next teardown is a plain one", "runner", j.id,
				"error", err)
		}

		if err := api.patch(context.WithoutCancel(ctx), "/vm", map[string]string{"state": stateResumed}); err != nil {
			p.log.Error("could not resume a workspace's VMM paused for its removal", "runner", j.id, "error", err)
		}
	}

	if err := api.patch(ctx, "/vm", map[string]string{"state": statePaused}); err != nil {
		return resume, fmt.Errorf("firecracker: %s: %w: pause it: %w", j.id, provider.ErrCheckoutUnread, err)
	}

	within := p.checkoutStopWithin
	if within <= 0 {
		within = guestcheckout.StopWithin
	}

	switch {
	case !time.Now().Before(sent.Add(within)):
		return resume, fmt.Errorf("firecracker: %s: %w: %w", j.id, provider.ErrCheckoutUnread, errSignalTooLate)
	case !stillHeld(stream):
		return resume, fmt.Errorf("firecracker: %s: %w: %w", j.id, provider.ErrCheckoutUnread, errFreezeLetGo)
	}

	// MARKED BEFORE IT IS SIGNALLED: a mark that cannot be written is no proof a later
	// teardown can read, so the removal is not carried out.
	if _, err := (durablefile.Installer{}).Install(j.dir(), savedStopFile, 0o600,
		func(io.Writer) error { return nil }); err != nil {
		return resume, fmt.Errorf("firecracker: %s: %w: mark it: %w", j.id, provider.ErrCheckoutUnread, err)
	}

	return resume, nil
}

// savedStopFile marks a jail whose VMM was paused for a removal on a saved checkout, which
// its guest can no longer change: its teardown, asked again, needs no guest.
const savedStopFile = "billet-saved-stop"

// savedStopMarked reports whether instance's jail carries the mark of a removal proved on
// a saved checkout.
func (p *Provider) savedStopMarked(instance string) bool {
	j, err := p.jailOf(instance)
	if err != nil {
		return false
	}

	info, err := os.Lstat(filepath.Join(j.dir(), savedStopFile))

	return err == nil && info.Mode().IsRegular()
}

// errSignalTooLate is a VMM not stopped because its checkout's freeze could have been let
// go before it was paused: it runs on.
var errSignalTooLate = errors.New("its guest answered too late to be paused while its checkout was held")

// errFreezeLetGo is a VMM not stopped because its guest closed the connection that holds
// its checkout's freeze, which it does before every thaw: it runs on.
var errFreezeLetGo = errors.New("its guest let go of its checkout's freeze before it was paused")

// heldProbe bounds the look at whether a guest still holds a freeze's connection.
const heldProbe = 20 * time.Millisecond

// stillHeld reports whether stream, a freeze's connection, is still open with nothing more
// written on it: a read that waits out heldProbe. Its close, anything the guest wrote, or a
// connection that cannot be given a deadline is not a freeze held.
func stillHeld(stream io.Reader) bool {
	d, ok := stream.(interface{ SetReadDeadline(t time.Time) error })
	if !ok || d.SetReadDeadline(time.Now().Add(heldProbe)) != nil {
		return false
	}

	var b [1]byte

	n, err := stream.Read(b[:])

	return n == 0 && errors.Is(err, os.ErrDeadlineExceeded)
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

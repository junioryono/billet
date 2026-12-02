package simulated

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/provider"
)

// A workspace's checkout, as its guest reports it (#1039): the harness serves the guest's
// checkout service on guestcheckout.Port (ServeGuest), and these speak its real protocol,
// so the plane, the wire and the node are proved against what a guest answers.

var _ provider.CheckoutKeeper = (*Provider)(nil)

// workspaceInstance is instance when it is a workspace's VMM this deployment runs.
func (p *Provider) workspaceInstance(instance string) (string, bool) {
	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	r, ok := p.host.instances[instance]
	if !ok || r.owner != p.owner || r.workload != provider.WorkloadWorkspace {
		return "", false
	}

	return r.id, true
}

// OpenCheckoutReport asks instance's guest for a report, and answers the connection its
// answer comes on, unread.
func (p *Provider) OpenCheckoutReport(ctx context.Context, instance string) (io.ReadWriteCloser, error) {
	if _, ok := p.workspaceInstance(instance); !ok {
		return nil, fmt.Errorf("simulated: %w: %s", provider.ErrNotWorkspace, instance)
	}

	stream, err := p.DialGuest(ctx, instance, guestcheckout.Port)
	if err != nil {
		return nil, err
	}

	if _, err := io.WriteString(stream, guestcheckout.RequestReport+"\n"); err != nil {
		return nil, errors.Join(fmt.Errorf("simulated: ask %s for its checkout: %w", instance, err), stream.Close())
	}

	return stream, nil
}

// DestroySaved stops instance only once its guest, its checkout frozen, reports it saved,
// holding the freeze until the instance is gone.
func (p *Provider) DestroySaved(ctx context.Context, instance string) (provider.Teardown, error) {
	id, ok := p.workspaceInstance(instance)
	if !ok {
		return provider.TeardownRequested, fmt.Errorf("simulated: %s: %w: no workspace's VMM to ask", instance,
			provider.ErrCheckoutUnread)
	}

	stream, err := p.DialGuest(ctx, instance, guestcheckout.Port)
	if err != nil {
		return provider.TeardownRequested, fmt.Errorf("simulated: %s: %w: %w", instance, provider.ErrCheckoutUnread,
			err)
	}
	defer stream.Close()

	sent := time.Now()

	if d, ok := stream.(interface{ SetDeadline(t time.Time) error }); ok {
		if err := d.SetDeadline(sent.Add(guestcheckout.AnswerBound)); err != nil {
			return provider.TeardownRequested, fmt.Errorf("simulated: %s: %w: %w", instance,
				provider.ErrCheckoutUnread, err)
		}
	}

	rep, err := guestcheckout.Ask(stream, guestcheckout.RequestFreeze)

	switch {
	case err != nil:
		return provider.TeardownRequested, fmt.Errorf("simulated: %s: %w: %w", instance, provider.ErrCheckoutUnread,
			err)
	case rep.State == guestcheckout.Unsaved:
		return provider.TeardownRequested, fmt.Errorf("simulated: %s: %w", instance, provider.ErrCheckoutUnsaved)
	case rep.State != guestcheckout.Saved:
		return provider.TeardownRequested, fmt.Errorf("simulated: %s: %w", instance, provider.ErrCheckoutUnread)
	case !time.Now().Before(sent.Add(guestcheckout.StopWithin)):
		return provider.TeardownRequested, fmt.Errorf("simulated: %s: %w: answered too late", instance,
			provider.ErrCheckoutUnread)
	case !stillHeld(stream):
		// LET GO BEFORE THE STOP: the guest closes its connection before every thaw, so a
		// write may have landed since its answer.
		return provider.TeardownRequested, fmt.Errorf("simulated: %s: %w: its guest let go of the freeze", instance,
			provider.ErrCheckoutUnread)
	}

	// STOPPED WHILE THE FREEZE IS HELD: the connection closes after.
	return p.Destroy(ctx, id)
}

// heldProbe bounds the look at whether a guest still holds a freeze's connection.
const heldProbe = 20 * time.Millisecond

// stillHeld reports whether stream is still open with nothing more written on it.
func stillHeld(stream io.Reader) bool {
	d, ok := stream.(interface{ SetReadDeadline(t time.Time) error })
	if !ok || d.SetReadDeadline(time.Now().Add(heldProbe)) != nil {
		return false
	}

	var b [1]byte

	n, err := stream.Read(b[:])

	return n == 0 && errors.Is(err, os.ErrDeadlineExceeded)
}

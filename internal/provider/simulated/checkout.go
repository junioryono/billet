package simulated

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/provider"
)

// A workspace's checkout, as its guest reports it (#1039): the harness serves the guest's
// checkout service on guestcheckout.Port (ServeGuest), and these speak its real protocol,
// so the plane, the wire and the node are proved against what a guest answers.

var (
	_ provider.CheckoutKeeper = (*Provider)(nil)
	_ provider.AgentStarter   = (*Provider)(nil)
)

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

// OpenAgentStart asks instance's guest for its owner's start of its agent (#1462), a restart
// when restart, and answers the connection its answer comes on, unread.
func (p *Provider) OpenAgentStart(ctx context.Context, instance string, restart bool) (io.ReadWriteCloser, error) {
	if _, ok := p.workspaceInstance(instance); !ok {
		return nil, fmt.Errorf("simulated: %w: %s", provider.ErrNotWorkspace, instance)
	}

	request := guestcheckout.RequestStartAgent
	if restart {
		request = guestcheckout.RequestRestartAgent
	}

	stream, err := p.DialGuest(ctx, instance, guestcheckout.Port)
	if err != nil {
		return nil, err
	}

	// AN ASKER GONE ALREADY SENDS NOTHING: the request changes the guest.
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(fmt.Errorf("simulated: ask %s for its agent's start: %w", instance, context.Cause(ctx)),
			stream.Close())
	}

	// A WRITE THAT BLOCKS ENDS WITH ITS ASKER'S CONTEXT, the stream closed under it.
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })

	_, err = io.WriteString(stream, request+"\n")

	if !stop() {
		return nil, errors.Join(fmt.Errorf("simulated: ask %s for its agent's start: %w", instance, context.Cause(ctx)),
			stream.Close())
	}

	if err != nil {
		return nil, errors.Join(fmt.Errorf("simulated: ask %s for its agent's start: %w", instance, err),
			stream.Close())
	}

	return stream, nil
}

// FinishSaved finishes the teardown of instance, which the caller stopped on a saved
// checkout: here, a teardown of what is left, since nothing here executes.
func (p *Provider) FinishSaved(ctx context.Context, instance string) error {
	id, ok := p.workspaceInstance(instance)
	if !ok {
		return nil
	}

	_, err := p.Destroy(ctx, id)

	return err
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
	case !guestcheckout.StillHeld(stream, heldProbe):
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

package firecracker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/provider"
)

// How long a node waits for a golden's guest at its hold.
const (
	// holdTimeout bounds a capture's wait for its golden build to reach its hold: a
	// boot and the agent's start, seconds on the reference node, and far longer on
	// a host under load. A guest that never holds is refused, never captured.
	holdTimeout = 10 * time.Minute
	// releaseTimeout bounds a restore's release of its fork. The fork resumes at its
	// hold's accept loop, which looks for a connection every second.
	releaseTimeout = time.Minute
	// holdPoll is how often a node asks again, and holdExchange how long one exchange
	// of the protocol's lines may take once the guest is reached.
	holdPoll     = 250 * time.Millisecond
	holdExchange = 10 * time.Second
	// holdRecheck bounds asking a guest once more, under its lease's lock, that it is
	// still at the hold it answered at moments before.
	holdRecheck = 10 * time.Second
)

// errNeverHeld is a golden build whose guest never answered at its hold: an image
// whose agent cannot hold, or a guest that never reached it. Nothing was paused.
var errNeverHeld = errors.New("the guest never reached its hold for capture")

// dialHold reaches a guest's hold: through its vsock (DialGuest), or a test's.
func (p *Provider) dialHold(ctx context.Context, instance string) (io.ReadWriteCloser, error) {
	if p.holdDialer != nil {
		return p.holdDialer(ctx, instance)
	}

	return p.DialGuest(ctx, instance, guesthold.Port)
}

// awaitHold waits for a golden build's guest to answer at its hold, within ctx and
// holdTimeout, so a capture pauses a guest that holds nothing per-lease and has
// nothing of a lease's left to do.
func (p *Provider) awaitHold(ctx context.Context, instance string) error {
	if err := p.askHold(ctx, instance, p.holdBound, guesthold.AwaitHeld, nil); err != nil {
		return fmt.Errorf("firecracker: %w: %s did not answer at its hold (is its image's agent one that "+
			"holds?): %w", errNeverHeld, instance, err)
	}

	return nil
}

// releaseHold releases a restored fork from the hold its golden was captured at, once
// its own metadata is in place, so its agent reads the fork's registration and nothing
// of the golden's.
//
// A RELEASE WRITTEN IS A RELEASE, ONCE THE GUEST STOPS LISTENING. The guest's hold
// closes its listener only when it is released, so after "release" has been written on
// any connection, a guest with nothing listening has gone on with the fork's metadata,
// though its "released" was lost: unwinding it then would destroy a runner that may
// already have registered.
func (p *Provider) releaseHold(ctx context.Context, instance string) error {
	var wrote atomic.Bool

	if err := p.askHold(ctx, instance, p.releaseBound, func(stream io.Reader) error {
		rw, ok := stream.(io.ReadWriter)
		if !ok {
			return errors.New("the guest's stream cannot be written")
		}

		r := bufio.NewReader(rw)

		if err := guesthold.Expect(r, guesthold.Held); err != nil {
			return err
		}

		if _, err := io.WriteString(rw, guesthold.Release+"\n"); err != nil {
			return fmt.Errorf("guesthold: write %q: %w", guesthold.Release, err)
		}

		wrote.Store(true)

		return guesthold.Expect(r, guesthold.Released)
	}, func(err error) bool {
		return wrote.Load() && errors.Is(err, provider.ErrNoGuestListener)
	}); err != nil {
		return fmt.Errorf("firecracker: %s was restored and its agent was not released from its hold: %w",
			instance, err)
	}

	return nil
}

// deadliner is a stream whose exchanges can be bounded.
type deadliner interface {
	SetDeadline(deadline time.Time) error
}

// askHold dials a guest's hold and runs exchange on it until one succeeds, asking
// again every holdPoll until bound or ctx ends, and answers the last failure. A guest
// not yet listening, a connection a resume cut, and a word that is not the protocol's
// are each asked about again: none of them is the guest at its hold. settled, when
// given, says which failure is the outcome asked for after all.
func (p *Provider) askHold(
	ctx context.Context, instance string, bound time.Duration, exchange func(io.Reader) error,
	settled func(error) bool,
) error {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	var last error

	for {
		last = p.askOnce(ctx, instance, exchange)
		if last == nil || (settled != nil && settled(last)) {
			return nil
		}

		wait := time.NewTimer(holdPoll)

		select {
		case <-ctx.Done():
			wait.Stop()

			return errors.Join(last, ctx.Err())
		case <-wait.C:
		}
	}
}

// askOnce is one connection to a guest's hold, its exchange bounded by holdExchange.
func (p *Provider) askOnce(ctx context.Context, instance string, exchange func(io.Reader) error) error {
	stream, err := p.dialHold(ctx, instance)
	if err != nil {
		return err
	}
	defer stream.Close()

	if d, ok := stream.(deadliner); ok {
		deadline := time.Now().Add(holdExchange)
		if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
			deadline = ctxDeadline
		}

		if err := d.SetDeadline(deadline); err != nil {
			return err
		}
	}

	return exchange(stream)
}

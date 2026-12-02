package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/junioryono/billet/internal/guesthold"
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
	// proveExchange bounds one exchange of a fork's proof: the guest's barrier, bounded
	// by guesthold.ProveBound, and the lines around it. proveTimeout bounds a restore's
	// whole wait for its fork to prove itself unique, reaching its hold among it (#938).
	proveExchange = guesthold.ProveBound + 30*time.Second
	proveTimeout  = 2 * proveExchange
)

// errNeverHeld is a golden build whose guest never answered at its hold: an image
// whose agent cannot hold, or a guest that never reached it. Nothing was paused.
var errNeverHeld = errors.New("the guest never reached its hold for capture")

// errNeverUnique is a fork that did not prove itself unique: it said it could not, or
// it never answered the proof. It is never released, so nothing of its lease ran.
var errNeverUnique = errors.New("the fork was not proved unique")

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
	if err := p.askHold(ctx, instance, p.holdBound, holdExchange, guesthold.AwaitHeld); err != nil {
		return fmt.Errorf("firecracker: %w: %s did not answer at its hold (is its image's agent one that "+
			"holds?): %w", errNeverHeld, instance, err)
	}

	return nil
}

// proveUnique asks a restored fork, still held, to make itself unique against this
// node's time, and answers the identity it proved (#938). A fork that says it cannot is
// refused at once; one that never answers is asked again until proveBound, and then
// refused: either way it is never released, so it runs nothing, and its caller unwinds
// it.
//
// THE NODE'S TIME IS READ AS IT IS WRITTEN, so the fork sets its clock to within the
// moment the line takes on vsock, rather than to a time its metadata was stamped with.
func (p *Provider) proveUnique(ctx context.Context, instance string) (guesthold.Identity, int, error) {
	var (
		id       guesthold.Identity
		revision int
	)

	err := p.askHold(ctx, instance, p.proveBound, proveExchange, func(stream io.Reader) error {
		rw, ok := stream.(io.ReadWriter)
		if !ok {
			return errors.New("the guest's stream cannot be written")
		}

		proved, n, err := guesthold.ProveUniqueRevision(rw, time.Now)
		if err != nil {
			return err
		}

		id, revision = proved, n

		return nil
	})
	if err != nil {
		return guesthold.Identity{}, 0, fmt.Errorf("firecracker: %w: %s: %w", errNeverUnique, instance, err)
	}

	return id, revision, nil
}

// releaseHold releases a restored fork from the hold its golden was captured at, once
// its own metadata is in place and it proved itself unique, so its agent reads the
// fork's registration and nothing of the golden's.
//
// ONLY A "released" IS A RELEASE. A fork that lost its answer is asked again, and a
// released guest goes on answering "released" for a while (guesthold), so the release
// is always heard; a guest with nothing listening proves nothing and is asked again
// until the bound, then unwound, since a fork never released runs nothing.
//
// ON A CONTEXT OF ITS OWN, bounded by releaseBound, once "release" was written whole:
// the caller's ending then says nothing about whether the fork was released, and
// unwinding a released fork would destroy a runner that may have registered. Until
// then, a caller that gave up is a fork never released (errAbandoned).
func (p *Provider) releaseHold(ctx context.Context, instance string) error {
	// WRITTEN WHOLE ONCE, the release's delivery is unknown and the caller's ending
	// decides nothing more: it is confirmed to its own bound. Until then, a caller that
	// gave up is a fork never released, and its ending ends the dial, the handshake and
	// the exchange it is in.
	var written atomic.Bool

	abandoned := func() error {
		if err := ctx.Err(); err != nil && !written.Load() {
			return fmt.Errorf("%w: %w", errAbandoned, err)
		}

		return nil
	}

	exchange := func(stream io.Reader, wrote func()) error {
		rw, ok := stream.(io.ReadWriter)
		if !ok {
			return errors.New("the guest's stream cannot be written")
		}

		return guesthold.ReleaseHeldIf(rw, abandoned, wrote)
	}

	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.releaseBound)
	defer cancel()

	var last error

	for {
		if err := abandoned(); err != nil {
			last = err

			break
		}

		last = p.releaseOnce(ctx, bounded, &written, instance, exchange)
		if last == nil || guesthold.Final(last) {
			break
		}

		if errors.Is(last, context.Canceled) && abandoned() != nil {
			last = errors.Join(errAbandoned, last)

			break
		}

		wait := time.NewTimer(holdPoll)

		select {
		case <-bounded.Done():
			wait.Stop()

			return fmt.Errorf("firecracker: %s was restored and its agent was not released from its hold: %w",
				instance, errors.Join(last, bounded.Err()))
		case <-wait.C:
		}
	}

	if last != nil {
		return fmt.Errorf("firecracker: %s was restored and its agent was not released from its hold: %w",
			instance, last)
	}

	return nil
}

// releaseOnce is one connection of a release: on the release's own bound, and, until
// "release" is written whole, on its caller's too, so the caller's ending interrupts
// the dial, the handshake or the exchange it is in. From the moment it is written whole
// the caller's ending ends nothing, this exchange's answer among it, and the
// confirmation goes on whatever the caller does.
func (p *Provider) releaseOnce(
	caller, bounded context.Context, written *atomic.Bool, instance string,
	exchange func(stream io.Reader, wrote func()) error,
) error {
	if written.Load() {
		return p.askOnce(bounded, instance, holdExchange, func(stream io.Reader) error {
			return exchange(stream, func() { written.Store(true) })
		})
	}

	once, cancel := context.WithCancel(bounded)
	defer cancel()

	stop := context.AfterFunc(caller, cancel)
	defer stop()

	return p.askOnce(once, instance, holdExchange, func(stream io.Reader) error {
		return exchange(stream, func() {
			written.Store(true)
			stop()
		})
	})
}

// errAbandoned is a release whose caller gave up before its "release" was written: the
// fork was never released, and asking again would only release what was abandoned.
var errAbandoned = errors.New("the restore was abandoned before its fork was released")

// deadliner is a stream whose exchanges can be bounded.
type deadliner interface {
	SetDeadline(deadline time.Time) error
}

// askHold dials a guest's hold and runs exchange on it, each bounded by per, until one
// succeeds, asking again every holdPoll until bound or ctx ends, and answers the last
// failure. A guest not yet listening, a connection a resume cut, and a word that is not
// the protocol's are each asked about again: none of them is the guest at its hold. A
// final answer (guesthold.Final) is not: asking again cannot change it.
func (p *Provider) askHold(
	ctx context.Context, instance string, bound, per time.Duration, exchange func(io.Reader) error,
) error {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	var last error

	for {
		last = p.askOnce(ctx, instance, per, exchange)
		if last == nil || guesthold.Final(last) || errors.Is(last, errAbandoned) {
			return last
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

// askOnce is one connection to a guest's hold, its exchange bounded by per.
func (p *Provider) askOnce(ctx context.Context, instance string, per time.Duration, exchange func(io.Reader) error) error {
	stream, err := p.dialHold(ctx, instance)
	if err != nil {
		return err
	}
	defer stream.Close()

	// A CONTEXT THAT ENDS ENDS THE EXCHANGE, not only the next dial: an answer that
	// arrives after its caller gave up is never read.
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()

	if d, ok := stream.(deadliner); ok {
		deadline := time.Now().Add(per)
		if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
			deadline = ctxDeadline
		}

		if err := d.SetDeadline(deadline); err != nil {
			return err
		}
	}

	return exchange(stream)
}

package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/provider"
)

// An application's golden build is handed its token and asked its hold here; this fails the
// build if it stops.
var _ provider.GoldenBuildHolder = (*Provider)(nil)

// PushBuildToken hands a golden build's guest its token (#518), over its root receiver on
// the jail's vsock, never its metadata, once: only a jail recorded as a build of the token's
// repository with an application is given one, and a receiver not yet listening is
// provider.ErrBuildTokenNotYet, which the next poll asks again.
//
// THE TOKEN IS REVOKED BEFORE THE GUEST IS CAPTURED, proved at GitHub by the control plane:
// the guest removes it before anything of the repository runs, but its bytes may outlive
// that in the guest's memory, and so in the golden every fork restores, where a revoked
// token reads nothing.
func (p *Provider) PushBuildToken(ctx context.Context, id string, tok agentauth.RepositoryToken) error {
	doc, err := tok.Document()
	if err != nil {
		return fmt.Errorf("firecracker: %w", err)
	}

	document := []byte(doc)
	defer clear(document)

	return p.withOwnJail(ctx, id, func(j jail) error {
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		switch {
		case res.Application == nil || res.Workspace != nil || res.Browser != "":
			return fmt.Errorf("firecracker: %s is not recorded as an application's golden build, so it is given "+
				"no build token", j.id)
		case !strings.EqualFold(res.Application.Repository, tok.Repository):
			return fmt.Errorf("firecracker: %s builds %s, so it is given no token for %s", j.id,
				bounded(res.Application.Repository), bounded(tok.Repository))
		case res.BuildTokenHeld:
			return nil
		}

		ctx, cancel := context.WithTimeout(ctx, secretsPushBound)
		defer cancel()

		stream, err := p.dialBuildReceiver(ctx, j, res)
		if err != nil {
			return err
		}
		defer stream.Close()

		answer, err := guestsecrets.PushToken(ctx, stream, document)
		if err != nil {
			return fmt.Errorf("firecracker: hand %s its build's token: %w: %w", j.id, errTokenUnanswered, err)
		}

		// THE REASON IS ONE OF A CLOSED SET, the guest's word, never anything it wrote.
		if answer.Outcome != guestsecrets.Held {
			return fmt.Errorf("firecracker: %s's receiver did not hold its build's token (%s): %w", j.id,
				answer.Reason, errTokenUnanswered)
		}

		res.BuildTokenHeld = true

		return p.writeResources(j, res)
	})
}

// dialBuildReceiver reaches a build's guest's receiver once: one not listening yet is
// provider.ErrBuildTokenNotYet, since its build starts it, and the next poll asks again.
func (p *Provider) dialBuildReceiver(ctx context.Context, j jail, res resources) (io.ReadWriteCloser, error) {
	var (
		stream io.ReadWriteCloser
		err    error
	)

	if p.secretsDialer != nil {
		stream, err = p.secretsDialer(ctx, j.id)
	} else {
		stream, err = p.dialJail(ctx, j, res, guestsecrets.Port)
	}

	switch {
	case errors.Is(err, provider.ErrNoGuestListener):
		return nil, fmt.Errorf("firecracker: %s: %w", j.id, provider.ErrBuildTokenNotYet)
	case err != nil:
		return nil, fmt.Errorf("firecracker: reach %s's receiver: %w", j.id, err)
	}

	return stream, nil
}

// GoldenHold asks a golden build's guest once, within holdExchange, where it is (#518): at
// its hold and claiming what it built, not yet listening there, or unfit for a reason of the
// hold's closed set. Anything else is an error, which the caller reads as could-not-tell.
func (p *Provider) GoldenHold(ctx context.Context, id string) (provider.GoldenHold, error) {
	var tokenHeld bool

	if err := p.withOwnJail(ctx, id, func(j jail) error {
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		tokenHeld = res.BuildTokenHeld

		return nil
	}); err != nil {
		return provider.GoldenHold{}, err
	}

	var (
		commit, digest string
		claimed        bool
	)

	err := p.askOnce(ctx, id, holdExchange, func(stream io.Reader) error {
		rw, ok := stream.(io.ReadWriter)
		if !ok {
			return errors.New("firecracker: the hold's stream cannot be written")
		}

		var err error
		commit, digest, claimed, err = guesthold.AskClaim(rw)

		return err
	})

	refusal, refused := errors.AsType[*guesthold.RefusalError](err)

	switch {
	case err == nil && claimed:
		return provider.GoldenHold{State: provider.HoldHeld, Commit: commit, Digest: digest, TokenHeld: tokenHeld}, nil
	case err == nil:
		return provider.GoldenHold{State: provider.HoldHeld, TokenHeld: tokenHeld}, nil
	case errors.Is(err, provider.ErrNoGuestListener):
		return provider.GoldenHold{State: provider.HoldNotYet, TokenHeld: tokenHeld}, nil
	case errors.Is(err, guesthold.ErrUnfit) && refused:
		return provider.GoldenHold{State: provider.HoldUnfit, Reason: refusal.Reason, TokenHeld: tokenHeld}, nil
	default:
		return provider.GoldenHold{}, fmt.Errorf("firecracker: ask %s's hold: %w", id, err)
	}
}

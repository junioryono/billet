package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/guesthold"
	"github.com/junioryono/billet/internal/guestsecrets"
	"github.com/junioryono/billet/internal/provider"
)

// An application's golden build is handed its token and asked its hold here; this fails the
// build if it stops.
var _ provider.GoldenBuildHolder = (*Provider)(nil)

const (
	// buildPushBound bounds a build token's push, and claimAttempt each ask of its hold's
	// claim, which golden_held makes at most twice: its dial, the guest's judgement at the
	// greeting (guestunique.UnfitBound, inside the hold's own exchange) and its answer.
	// Together under the bound the control plane holds one poll to.
	buildPushBound = 4 * time.Second
	claimAttempt   = vsockHandshakeTimeout + holdExchange
)

// PushBuildToken hands a golden build's guest its token (#518), over its root receiver on
// the jail's vsock, never its metadata, once: only a jail recorded as a build of the token's
// repository, by name and by GitHub's id, with an application, and not yet being captured,
// is given one, and a receiver not yet listening is provider.ErrBuildTokenNotYet, which the
// next poll asks again.
//
// RECORDED BEFORE A BYTE OF IT IS WRITTEN, by fingerprint and expiry, under the lease's lock
// a capture judges under: whichever control plane asks for the capture must clear every
// token this jail records, so none can reach the guest unknown to it. A record that cannot
// be written pushes nothing.
func (p *Provider) PushBuildToken(ctx context.Context, id string, repositoryID int64,
	tok agentauth.RepositoryToken,
) error {
	doc, err := tok.Document()
	if err != nil {
		return fmt.Errorf("firecracker: %w", err)
	}

	document := []byte(doc)
	defer clear(document)

	fingerprint := agentauth.TokenFingerprint(tok.Token.Reveal())

	// THE PUSH'S BOUND COUNTS ITS WAIT FOR THE LEASE'S LOCK, which a capture may hold.
	ctx, cancel := context.WithTimeout(ctx, buildPushBound)
	defer cancel()

	return p.withOwnJail(ctx, id, func(j jail) error {
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		recorded := slices.ContainsFunc(res.BuildTokens, func(t pushedToken) bool { return t.Fingerprint == fingerprint })

		switch {
		case res.Application == nil || res.Workspace != nil || res.Browser != "":
			return fmt.Errorf("firecracker: %s is not recorded as an application's golden build, so it is given "+
				"no build token", j.id)
		case !strings.EqualFold(res.Application.Repository, tok.Repository) ||
			res.Application.RepositoryID != repositoryID:
			return fmt.Errorf("firecracker: %s builds %s (%d), so it is given no token for %s (%d)", j.id,
				bounded(res.Application.Repository), res.Application.RepositoryID, bounded(tok.Repository),
				repositoryID)
		case res.BuildTokenHeld:
			return nil
		case len(res.Captures) > 0:
			return fmt.Errorf("firecracker: %s is being captured, so it is given no build token", j.id)
		case !recorded && len(res.BuildTokens) >= provider.MaxBuildTokens:
			return fmt.Errorf("firecracker: %s was pushed %d build tokens, all a build is pushed", j.id,
				len(res.BuildTokens))
		}

		stream, err := p.dialBuildReceiver(ctx, j, res)
		if err != nil {
			return err
		}
		defer stream.Close()

		if !recorded {
			res.BuildTokens = append(res.BuildTokens, pushedToken{Fingerprint: fingerprint, ExpiresAt: tok.Expiration})

			if err := p.writeResources(j, res); err != nil {
				return fmt.Errorf("firecracker: record %s's build token before it is pushed: %w", j.id, err)
			}
		}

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

// GoldenHold asks a golden build's guest where it is (#518): at its hold and claiming what
// it built, not yet listening there, or unfit for a reason of the hold's closed set; with
// every token its jail recorded. Anything else is an error, which the caller reads as
// could-not-tell: a guest a failed capture left paused answers nothing, and so is never
// captured again here.
func (p *Provider) GoldenHold(ctx context.Context, id string) (provider.GoldenHold, error) {
	// ONE BUDGET FOR THE LEASE'S LOCK AND BOTH ASKS, so the poll's bound is never outrun.
	ctx, cancel := context.WithTimeout(ctx, 2*claimAttempt)
	defer cancel()

	var res resources

	if err := p.withOwnJail(ctx, id, func(j jail) error {
		var err error
		res, err = resourcesOf(j)

		return err
	}); err != nil {
		return provider.GoldenHold{}, err
	}

	tokens := make([]provider.PushedToken, 0, len(res.BuildTokens))
	for _, t := range res.BuildTokens {
		tokens = append(tokens, provider.PushedToken{Fingerprint: t.Fingerprint, ExpiresAt: t.ExpiresAt})
	}

	hold, err := p.askClaim(ctx, id)
	if err != nil {
		return provider.GoldenHold{}, err
	}

	hold.TokenHeld, hold.Tokens = res.BuildTokenHeld, tokens

	return hold, nil
}

// askClaim asks a build's hold what it built, and once more when the guest ended the
// connection before a byte of its claim: a guest whose billet predates the claim answers
// so both times, and is held claiming none; one whose connection was cut answers the second.
func (p *Provider) askClaim(ctx context.Context, id string) (provider.GoldenHold, error) {
	var (
		commit, digest string
		claimed        bool
		err            error
	)

	for range 2 {
		// EACH ASK BOUNDED WHOLE, its dial included.
		attempt, cancel := context.WithTimeout(ctx, claimAttempt)
		err = p.askOnce(attempt, id, holdExchange, func(stream io.Reader) error {
			rw, ok := stream.(io.ReadWriter)
			if !ok {
				return errors.New("firecracker: the hold's stream cannot be written")
			}

			var err error
			commit, digest, claimed, err = guesthold.AskClaim(rw)

			return err
		})

		cancel()

		if !errors.Is(err, guesthold.ErrClaimUnanswered) {
			break
		}
	}

	refusal, refused := errors.AsType[*guesthold.RefusalError](err)

	switch {
	case err == nil && claimed:
		return provider.GoldenHold{State: provider.HoldHeld, Commit: commit, Digest: digest}, nil
	case err == nil, errors.Is(err, guesthold.ErrClaimUnanswered):
		return provider.GoldenHold{State: provider.HoldHeld}, nil
	case errors.Is(err, provider.ErrNoGuestListener):
		return provider.GoldenHold{State: provider.HoldNotYet}, nil
	case errors.Is(err, guesthold.ErrUnfit) && refused:
		return provider.GoldenHold{State: provider.HoldUnfit, Reason: refusal.Reason}, nil
	default:
		return provider.GoldenHold{}, fmt.Errorf("firecracker: ask %s's hold: %w", id, err)
	}
}

// errClaimMismatch is a guest at its hold claiming another build than the one its capture
// names, or none: unfit to be captured as that application's golden, for good.
var errClaimMismatch = fmt.Errorf("%w: the guest at its hold claims no build of the application the capture names",
	guesthold.ErrUnfit)

// claimsApplication is the hold's exchange a capture of an application's build rechecks with
// under the lease's lock: held, claiming exactly the application the capture names.
func claimsApplication(app provider.GoldenApplication) func(io.Reader) error {
	return func(stream io.Reader) error {
		rw, ok := stream.(io.ReadWriter)
		if !ok {
			return errors.New("firecracker: the hold's stream cannot be written")
		}

		commit, digest, claimed, err := guesthold.AskClaim(rw)

		switch {
		case err != nil:
			return err
		case !claimed || commit != app.Commit || digest != app.Digest:
			return errClaimMismatch
		}

		return nil
	}
}

// CaptureApplication is Capture for a build recorded with an application (#518): refused
// unless app is the one its jail recorded at launch and every token the jail recorded
// pushed is among cleared, judged under the lease's lock, which a push takes too.
func (p *Provider) CaptureApplication(ctx context.Context, id, snapshot, scope string, app provider.GoldenApplication,
	cleared []provider.ClearedToken,
) (provider.SnapshotEvidence, error) {
	return p.capture(ctx, id, snapshot, scope, &app, cleared)
}

var (
	// errTokenUncleared is a capture asked of a build whose jail records a token the capture
	// was not told is cleared: one the asker may not know of, which may still be live.
	errTokenUncleared = errors.New("a token pushed to its guest is not among those the capture clears")
	// errTokenLive is a capture clearing a token as expired that this host's clock says is
	// not yet past its expiry by provider.BuildTokenSkew.
	errTokenLive = errors.New("a token the capture clears as expired is not past its expiry on this host's clock")
)

// buildNow is the clock a capture holds a token cleared as expired to.
func (p *Provider) buildNow() time.Time {
	if p.buildClock != nil {
		return p.buildClock()
	}

	return time.Now()
}

// admitCapture is what a capture of a build is held to by what its jail recorded: an
// application's build only by a capture naming that application and clearing every token
// pushed to its guest, each proved revoked or past its expiry on this host's clock as well
// as the control plane's; and a build of its image alone only by a capture naming none.
func admitCapture(id string, res resources, app *provider.GoldenApplication, cleared []provider.ClearedToken,
	now time.Time,
) error {
	switch {
	case res.Application == nil && app == nil:
		return nil
	case res.Application == nil:
		return fmt.Errorf("firecracker: %s was not launched as an application's build", id)
	case app == nil:
		return fmt.Errorf("firecracker: %s is an application's build, and is captured only by a capture naming "+
			"its application and the tokens it clears", id)
	case !strings.EqualFold(app.Repository, res.Application.Repository) ||
		app.RepositoryID != res.Application.RepositoryID || app.Commit != res.Application.Commit ||
		app.Digest != res.Application.Digest:
		return fmt.Errorf("firecracker: %s was launched to build another application than the capture names", id)
	}

	for _, t := range res.BuildTokens {
		at := slices.IndexFunc(cleared, func(c provider.ClearedToken) bool { return c.Fingerprint == t.Fingerprint })

		switch {
		case at < 0:
			return fmt.Errorf("firecracker: %s: %w", id, errTokenUncleared)
		case !cleared[at].Revoked && now.Before(t.ExpiresAt.Add(provider.BuildTokenSkew)):
			return fmt.Errorf("firecracker: %s: %w", id, errTokenLive)
		}
	}

	return nil
}

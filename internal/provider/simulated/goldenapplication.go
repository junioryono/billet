package simulated

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/provider"
)

// An application's golden build, modelled (#518): a build's guest takes the token it is
// pushed, records it first, and once it holds one is at its hold claiming the application it
// was launched to build, or claiming none when its image predates the claim.
var _ provider.GoldenBuildHolder = (*Provider)(nil)

// recordApplication records what a golden build was launched to bring up.
func (p *Provider) recordApplication(name string, app provider.GoldenApplication) {
	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	if r, ok := p.host.instances[name]; ok {
		r.application = &app
	}
}

// ScriptOlderBuildGuest makes every application build's guest from now on one whose image
// predates the claim: it holds, claiming nothing it built.
func (h *Host) ScriptOlderBuildGuest(older bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.olderBuildGuest = older
}

// buildLocked is instance's record when it is this deployment's application build; the
// caller holds the host's lock.
func (p *Provider) buildLocked(instance string) (*record, error) {
	r, ok := p.host.instances[instance]
	switch {
	case !ok || r.owner != p.owner:
		return nil, fmt.Errorf("simulated: there is no microVM %s", instance)
	case r.workload != provider.WorkloadGoldenBuild || r.application == nil:
		return nil, fmt.Errorf("simulated: %s is not recorded as an application's golden build", instance)
	}

	return r, nil
}

// PushBuildToken hands a build's guest its token, recorded by fingerprint and expiry before
// the guest takes it, only for a build of the token's repository not yet captured.
func (p *Provider) PushBuildToken(ctx context.Context, instance string, tok agentauth.RepositoryToken) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if err := tok.Validate(); err != nil {
		return fmt.Errorf("simulated: %w", err)
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	r, err := p.buildLocked(instance)
	if err != nil {
		return err
	}

	fingerprint := agentauth.TokenFingerprint(tok.Token.Reveal())

	switch {
	case !strings.EqualFold(r.application.Repository, tok.Repository):
		return fmt.Errorf("simulated: %s builds %s, so it is given no token for %s", instance,
			r.application.Repository, tok.Repository)
	case r.captured:
		return fmt.Errorf("simulated: %s is being captured, so it is given no build token", instance)
	case r.buildTokenHeld:
		return nil
	}

	if !slices.ContainsFunc(r.buildTokens, func(t provider.PushedToken) bool { return t.Fingerprint == fingerprint }) {
		if len(r.buildTokens) >= provider.MaxBuildTokens {
			return fmt.Errorf("simulated: %s was pushed every token a build is pushed", instance)
		}

		r.buildTokens = append(r.buildTokens, provider.PushedToken{Fingerprint: fingerprint,
			ExpiresAt: tok.Expiration})
	}

	r.buildTokenHeld = true

	return nil
}

// GoldenHold answers where a build's guest is: not yet at its hold until it holds a token,
// then held claiming the application it was launched to build, or none for an older image.
func (p *Provider) GoldenHold(ctx context.Context, instance string) (provider.GoldenHold, error) {
	if err := ctx.Err(); err != nil {
		return provider.GoldenHold{}, err
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	r, err := p.buildLocked(instance)
	if err != nil {
		return provider.GoldenHold{}, err
	}

	hold := provider.GoldenHold{State: provider.HoldNotYet, TokenHeld: r.buildTokenHeld,
		Tokens: slices.Clone(r.buildTokens)}

	switch {
	case !r.buildTokenHeld:
	case p.host.olderBuildGuest:
		hold.State = provider.HoldHeld
	default:
		hold.State, hold.Commit, hold.Digest = provider.HoldHeld, r.application.Commit, r.application.Digest
	}

	return hold, nil
}

// errTokenUncleared is a capture that leaves a token the build's guest was pushed uncleared.
var errTokenUncleared = errors.New("simulated: a token pushed to the build's guest is not among those the " +
	"capture clears")

// CaptureApplication captures an application's build, refused unless app is the one it was
// launched with and every token recorded pushed is cleared.
func (p *Provider) CaptureApplication(ctx context.Context, instance, snapshot, scope string,
	app provider.GoldenApplication, cleared []string,
) (provider.SnapshotEvidence, error) {
	if err := ctx.Err(); err != nil {
		return provider.SnapshotEvidence{}, err
	}

	if err := provider.CheckScope(scope); err != nil {
		return provider.SnapshotEvidence{}, fmt.Errorf("simulated: %w", err)
	}

	builder, ours := provider.LeaseOf(instance)
	if !ours {
		return provider.SnapshotEvidence{}, fmt.Errorf("simulated: %s names no lease", instance)
	}

	p.host.mu.Lock()
	defer p.host.mu.Unlock()

	r, err := p.buildLocked(instance)
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	if *r.application != app {
		return provider.SnapshotEvidence{}, fmt.Errorf("simulated: %s was launched to build another application "+
			"than the capture names", instance)
	}

	for _, t := range r.buildTokens {
		if !slices.Contains(cleared, t.Fingerprint) {
			return provider.SnapshotEvidence{}, errTokenUncleared
		}
	}

	return p.captureLocked(r, builder, snapshot, scope)
}

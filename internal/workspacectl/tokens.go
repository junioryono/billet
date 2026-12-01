package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/workspace"
)

// A workspace's repository token (#1001, ADR-017): minted through its target's
// workspaces App, after GitHub says by the owner's ids that they may still write, for
// every VMM the workspace starts in, carried by the start, and minted again and
// delivered before github.RepositoryTokenRenewal is left on the last.
//
// THE TOKENS LIVE IN THIS PROCESS'S MEMORY AND NOWHERE ELSE: the ledger keeps nobody's
// GitHub token. A controller that starts (a restart, a failover) knows none, so it mints
// every running workspace a fresh one on its first pass; a token an earlier process
// minted lives out its hour unrevoked, which is the one window this leaves.

const (
	// tokenRetry is how long a mint or a delivery GitHub or the node could not answer
	// waits before it is asked again.
	tokenRetry = 30 * time.Second
	// tokenRefusedRetry is how long an owner GitHub refused, or an installation whose
	// grant was not the one asked, waits before it is proved again: neither changes
	// by being asked at once.
	tokenRefusedRetry = github.RepositoryTokenRenewal
	// tokenRevokeBound is how long one revocation billet starts itself is given, on a
	// context the pass's cancellation does not reach.
	tokenRevokeBound = 10 * time.Second
)

// computeTokens is what this process knows of one workspace compute's tokens.
type computeTokens struct {
	// live is every token minted for the compute that has not expired, newest last:
	// each may be in its guest, so each is revoked when the compute ends or its owner
	// is refused.
	live []github.RepositoryToken
	// delivered says the newest is proved in the guest: its start or its deliver was
	// answered OK.
	delivered bool
	// retryAt is when a mint or a delivery that failed is asked again.
	retryAt time.Time
	// refusal is GitHub's definite refusal of the owner the compute runs without a
	// token for, as the ledger records it.
	refusal workspace.TokenRefusal
}

// newest is the newest live token, and whether there is one.
func (s *computeTokens) newest() (github.RepositoryToken, bool) {
	if len(s.live) == 0 {
		return github.RepositoryToken{}, false
	}

	return s.live[len(s.live)-1], true
}

// prune drops the tokens that have expired, which nothing needs to revoke.
func (s *computeTokens) prune(now time.Time) {
	kept := s.live[:0]

	for _, tok := range s.live {
		if now.Before(tok.ExpiresAt()) {
			kept = append(kept, tok)
		}
	}

	if len(kept) == 0 {
		s.delivered = false
	}

	s.live = kept
}

// tokensOf is the state of a compute's tokens, made on first use.
func (c *Controller) tokensOf(compute string) *computeTokens {
	st, ok := c.tokens[compute]
	if !ok {
		st = &computeTokens{}
		c.tokens[compute] = st
	}

	return st
}

// tokenDelivery is a minted token as the node wire carries it: the one conversion from
// GitHub's words into the wire's.
func tokenDelivery(tok github.RepositoryToken) nodeapi.WorkspaceDelivery {
	return nodeapi.WorkspaceDelivery{Kind: nodeapi.DeliveryRepositoryToken, Repository: tok.Repository,
		Token: nodeapi.Credential(tok.Bearer()), ExpiresAt: tok.ExpiresAt()}
}

// refusalOf is GitHub's definite refusal err carries, or "" for none: anything else,
// a scope mismatch included, is could-not-tell.
func refusalOf(err error) workspace.TokenRefusal {
	switch {
	case errors.Is(err, github.ErrNoWriteAccess):
		return workspace.TokenNoWriteAccess
	case errors.Is(err, github.ErrNotCovered):
		return workspace.TokenNotCovered
	case errors.Is(err, github.ErrOutsideTarget):
		return workspace.TokenOutsideTarget
	default:
		return ""
	}
}

// mintOutcome is what a mint came to.
type mintOutcome int

const (
	// mintUndecided is GitHub not answering, or answering with a grant billet refused:
	// nothing is known of the owner, and the token in the guest, if any, is kept.
	mintUndecided mintOutcome = iota
	// mintMinted is a token minted for the one repository, the owner proved.
	mintMinted
	// mintRefused is GitHub's word that the owner may not have one.
	mintRefused
)

// mint proves ws's owner may still write and mints the compute's next token, recording
// what came of it: a token is kept as live, undelivered; a definite refusal revokes
// every live token and records why; anything else waits, a scope mismatch for longer.
func (c *Controller) mint(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	st *computeTokens,
) (github.RepositoryToken, mintOutcome) {
	now := c.now()

	tok, err := c.access.Mint(ctx, ws)
	if err == nil {
		st.live = append(st.live, tok)
		st.delivered, st.retryAt = false, time.Time{}

		return tok, mintMinted
	}

	if why := refusalOf(err); why != "" {
		c.log.Warn("GitHub refused a workspace's owner a repository token; its VMM runs without one, and every "+
			"token it was given is revoked", "workspace", ws.ID, "compute", cmp.ID, "repository", ws.Repository,
			"reason", why.Describe(), "proved_again_in", tokenRefusedRetry)

		c.revokeAll(ctx, st)
		st.refusal, st.retryAt = why, now.Add(tokenRefusedRetry)
		c.recordRefusal(ctx, ws, why)

		return github.RepositoryToken{}, mintRefused
	}

	if errors.Is(err, github.ErrScopeMismatch) {
		// THE INSTALLATION'S CONFIGURATION, NOT A PASSING FAULT: asked again at once it
		// answers the same, so it backs off, and says so where an operator looks.
		c.log.Error("GitHub minted a workspace's token with a grant other than the one repository and two "+
			"permissions asked; it was revoked, the token the guest holds is kept, and the mint is asked again "+
			"later: check the workspaces App installation's repository selection",
			"workspace", ws.ID, "compute", cmp.ID, "repository", ws.Repository, "asked_again_in", tokenRefusedRetry,
			"error", err)

		st.retryAt = now.Add(tokenRefusedRetry)

		return github.RepositoryToken{}, mintUndecided
	}

	c.log.Warn("could not mint a workspace's repository token; it is asked again", "workspace", ws.ID,
		"compute", cmp.ID, "repository", ws.Repository, "asked_again_in", tokenRetry, "error", err)

	st.retryAt = now.Add(tokenRetry)

	return github.RepositoryToken{}, mintUndecided
}

// recordRefusal records why ws runs without a token, or clears it, when the ledger
// says otherwise. Best effort: it is what the owner is shown, and decides nothing.
func (c *Controller) recordRefusal(ctx context.Context, ws workspace.Workspace, why workspace.TokenRefusal) {
	if ws.TokenRefusal == why {
		return
	}

	if err := c.alloc.SetWorkspaceTokenRefusal(ctx, ws.ID, why); err != nil {
		c.log.Warn("could not record why a workspace has no repository token", "workspace", ws.ID, "error", err)
	}
}

// revokeAll revokes every live token of a compute and forgets them; one GitHub did not
// confirm is asked again on later passes until it expires.
func (c *Controller) revokeAll(ctx context.Context, st *computeTokens) {
	for _, tok := range st.live {
		c.revoke(ctx, tok)
	}

	st.live, st.delivered = nil, false
}

// revoke ends one token at GitHub, on a context of its own, or keeps it to be asked
// again.
func (c *Controller) revoke(ctx context.Context, tok github.RepositoryToken) {
	revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenRevokeBound)
	defer cancel()

	if err := c.access.Revoke(revokeCtx, tok); err != nil {
		c.log.Warn("could not revoke a workspace's repository token; it is asked again until it expires",
			"repository", tok.Repository, "expires", tok.ExpiresAt(), "error", err)

		c.revoking = append(c.revoking, tok)
	}
}

// retryRevocations asks GitHub again to revoke every token it did not confirm, and
// drops those that have expired.
func (c *Controller) retryRevocations(ctx context.Context) {
	if c.access == nil || len(c.revoking) == 0 {
		return
	}

	pending := c.revoking
	c.revoking = nil
	now := c.now()

	for _, tok := range pending {
		if now.Before(tok.ExpiresAt()) {
			c.revoke(ctx, tok)
		}
	}
}

// forgetTokens revokes the tokens of every compute no longer open: its VMM is gone,
// and a token its guest copied out must not outlive it.
func (c *Controller) forgetTokens(ctx context.Context, open map[string]bool) {
	for id, st := range c.tokens {
		if open[id] {
			continue
		}

		if c.access != nil {
			c.revokeAll(ctx, st)
		}

		delete(c.tokens, id)
	}
}

// startToken is what a workspace's start delivers: its repository token, minted now or
// one minted for this compute and not yet at its renewal point (a start asked again
// after a lost answer). ready false is a start that waits for its token, GitHub having
// not answered; a start whose owner GitHub refused goes ahead without one (#1001).
func (c *Controller) startToken(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	target nodeplane.WorkspaceTarget,
) ([]nodeapi.WorkspaceDelivery, bool) {
	if c.access == nil {
		// NOTHING HERE CAN MINT: no target has a workspaces App now.
		return nil, true
	}

	if ws.OwnerID <= 0 || ws.OrganisationID <= 0 || ws.RepositoryID <= 0 {
		c.recordRefusal(ctx, ws, workspace.TokenIDsUnrecorded)

		return nil, true
	}

	// A PROCESS BELOW THE TOKEN'S WIRE IS SENT NO START, so it is minted nothing that
	// could not be delivered.
	if target.Wire < nodeapi.VersionRepositoryToken {
		return nil, false
	}

	st := c.tokensOf(cmp.ID)
	now := c.now()
	st.prune(now)

	if tok, ok := st.newest(); ok && now.Before(tok.RenewBy()) {
		return []nodeapi.WorkspaceDelivery{tokenDelivery(tok)}, true
	}

	if now.Before(st.retryAt) {
		// A REFUSED OWNER'S START GOES AHEAD WITHOUT A TOKEN; one GitHub has not answered
		// about waits for it.
		return nil, st.refusal != ""
	}

	tok, outcome := c.mint(ctx, ws, cmp, st)

	switch outcome {
	case mintMinted:
		return []nodeapi.WorkspaceDelivery{tokenDelivery(tok)}, true
	case mintRefused:
		return nil, true
	default:
		return nil, false
	}
}

// startedWithToken records that a start carrying deliveries was answered OK: its token
// is in the guest, and its workspace runs with one.
func (c *Controller) startedWithToken(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	deliveries []nodeapi.WorkspaceDelivery,
) {
	if len(deliveries) == 0 {
		return
	}

	st := c.tokensOf(cmp.ID)
	st.delivered, st.refusal = true, ""
	c.recordRefusal(ctx, ws, "")
}

// renewTokens carries every running workspace's token one step further: a token due
// for renewal, or none known (a controller that started since), is minted, proving the
// owner again, and delivered; a token minted and not yet proved delivered is delivered
// again; an owner GitHub refused is proved again only after a wait.
func (c *Controller) renewTokens(ctx context.Context) error {
	c.retryRevocations(ctx)

	if c.access == nil {
		return nil
	}

	open, err := c.alloc.OpenWorkspaceComputes(ctx)
	if err != nil {
		return err
	}

	var errs []error

	for idx := range open {
		cmp := &open[idx]
		if cmp.Kind != workspace.KindWorkspace || cmp.Phase != workspace.PhaseRunning {
			continue
		}

		if err := c.renewToken(ctx, *cmp); err != nil {
			errs = append(errs, fmt.Errorf("compute %s: %w", cmp.ID, err))
		}
	}

	return errors.Join(errs...)
}

// renewToken is renewTokens for one running workspace compute.
func (c *Controller) renewToken(ctx context.Context, cmp workspace.Compute) error {
	ws, err := c.alloc.Workspace(ctx, cmp.WorkspaceID)
	if err != nil {
		return err
	}

	// ONLY A RUNNING WORKSPACE'S CURRENT VMM: one starting is given its token by its
	// start, and one suspending or being destroyed is about to end, its tokens revoked.
	if ws.State != workspace.StateRunning || ws.CurrentCompute != cmp.ID {
		return nil
	}

	if ws.OwnerID <= 0 || ws.OrganisationID <= 0 || ws.RepositoryID <= 0 {
		c.recordRefusal(ctx, ws, workspace.TokenIDsUnrecorded)

		return nil
	}

	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok || target.Wire < nodeapi.VersionRepositoryToken {
		return nil
	}

	st := c.tokensOf(cmp.ID)
	now := c.now()
	st.prune(now)

	newest, has := st.newest()

	switch {
	case has && st.delivered && now.Before(newest.RenewBy()):
		return nil
	case now.Before(st.retryAt):
		return nil
	}

	tok := newest

	if !has || !now.Before(newest.RenewBy()) {
		minted, outcome := c.mint(ctx, ws, cmp, st)
		if outcome != mintMinted {
			return nil
		}

		tok = minted
	}

	res, _, err := c.ask(ctx, cmp.Node, nodeapi.CommandWorkspaceDeliver, nodeapi.WorkspaceCommand{
		Compute: cmp.ID, Provider: cmp.Provider, Workspace: ws.ID, Repository: ws.Repository,
		Deliveries: []nodeapi.WorkspaceDelivery{tokenDelivery(tok)},
	}, nodeplane.WorkspaceDispatch{Provider: cmp.Provider, MinWire: nodeapi.VersionRepositoryToken})
	if err == nil && !res.OK {
		err = errors.New(res.Error)
	}

	if err != nil {
		// COULD-NOT-TELL: the token may be in the guest, so it stays live, and it is
		// delivered again, not minted again, while it is before its renewal point.
		st.retryAt = now.Add(tokenRetry)

		return fmt.Errorf("deliver %s's repository token on %s: %w", ws.ID, cmp.Node, err)
	}

	st.delivered, st.refusal, st.retryAt = true, "", time.Time{}
	c.recordRefusal(ctx, ws, "")

	return nil
}

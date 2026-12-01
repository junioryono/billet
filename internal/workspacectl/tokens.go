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
// minted lives out its hour unrevoked, which is the one window this leaves (#1104).
//
// NOTHING HERE WAITS LONG ON GITHUB INSIDE A PASS: a mint is bounded, a revocation is
// queued and at most tokenRevokesAPass of them are asked a pass, each bounded, so a
// GitHub that stalls delays tokens and never the rest of the reconciler.

const (
	// tokenRetry is how long a mint or a delivery GitHub or the node could not answer
	// first waits before it is asked again; each further failure doubles it, up to
	// tokenRefusedRetry, so a fault that persists costs few proofs.
	tokenRetry = 30 * time.Second
	// tokenRefusedRetry is how long an owner GitHub refused, or an installation whose
	// grant was not the one asked, waits before it is proved again: neither changes
	// by being asked at once.
	tokenRefusedRetry = github.RepositoryTokenRenewal
	// tokenMintBound bounds one mint, its proof's reads included.
	tokenMintBound = 90 * time.Second
	// tokenRevokeBound is how long one revocation billet starts itself is given, on a
	// context the pass's cancellation does not reach, and tokenRevokesAPass how many are
	// asked in one pass.
	tokenRevokeBound  = 10 * time.Second
	tokenRevokesAPass = 8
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
	// retryAt is when a mint or a delivery that failed is asked again, and failures how
	// many have failed in a row since the last outcome GitHub decided.
	retryAt  time.Time
	failures int
	// refused says GitHub's latest word on the owner was a refusal, and refusal why: the
	// one outcome a start goes ahead without a token on. known says this process has an
	// outcome to show, so the ledger's word from an earlier process is not cleared
	// before it has one.
	refused bool
	refusal workspace.TokenRefusal
	known   bool
}

// pendingRevocation is a token GitHub has not confirmed revoked, asked again at
// nextTry until it does or the token expires.
type pendingRevocation struct {
	tok     github.RepositoryToken
	nextTry time.Time
	tries   int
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

// backoff is how long the failures-th failure in a row waits: tokenRetry, doubled for
// each further one, never past tokenRefusedRetry.
func backoff(failures int) time.Duration {
	wait := tokenRetry

	for range max(failures-1, 0) {
		wait *= 2
		if wait >= tokenRefusedRetry {
			return tokenRefusedRetry
		}
	}

	return wait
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
		Token: nodeapi.NewCredential(tok.Bearer()), ExpiresAt: tok.ExpiresAt()}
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
// every live token and records why; anything else waits, longer each time.
func (c *Controller) mint(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	st *computeTokens,
) (github.RepositoryToken, mintOutcome) {
	now := c.now()

	mintCtx, cancel := context.WithTimeout(ctx, tokenMintBound)
	defer cancel()

	tok, err := c.access.Mint(mintCtx, ws)

	// WHAT A REFUSED ANSWER CARRIED AND GITHUB DID NOT CONFIRM REVOKED is asked again
	// until it expires, whatever else came of the mint: it may reach more than was asked.
	if left, ok := errors.AsType[*github.UnrevokedTokens](err); ok {
		for _, unrevoked := range left.Tokens {
			c.queueRevocation(unrevoked, now)
		}
	}

	switch why := refusalOf(err); {
	case err == nil:
		st.live = append(st.live, tok)
		st.delivered, st.retryAt, st.failures = false, time.Time{}, 0

		return tok, mintMinted
	case why != "":
		c.log.Warn("GitHub refused a workspace's owner a repository token; its VMM runs without one, and every "+
			"token it was given is revoked", "workspace", ws.ID, "compute", cmp.ID, "repository", ws.Repository,
			"reason", why.Describe(), "proved_again_in", tokenRefusedRetry)

		c.revokeAll(st, now)
		st.refused, st.refusal, st.known = true, why, true
		st.retryAt, st.failures = now.Add(tokenRefusedRetry), 0
		c.recordRefusal(ctx, ws, why)

		return github.RepositoryToken{}, mintRefused
	case errors.Is(err, github.ErrScopeMismatch):
		// THE INSTALLATION'S CONFIGURATION, NOT A PASSING FAULT: asked again at once it
		// answers the same, so it backs off, and says so where an operator looks. The
		// owner was just proved, so the token the guest holds is kept.
		c.log.Error("GitHub minted a workspace's token with a grant other than the one repository and two "+
			"permissions asked; GitHub was asked to revoke it, the token the guest holds is kept, and the mint is "+
			"asked again later: check the workspaces App installation's repository selection",
			"workspace", ws.ID, "compute", cmp.ID, "repository", ws.Repository, "asked_again_in", tokenRefusedRetry,
			"error", err)

		st.refused, st.retryAt = false, now.Add(tokenRefusedRetry)

		return github.RepositoryToken{}, mintUndecided
	default:
		st.failures++
		wait := backoff(st.failures)

		c.log.Warn("could not mint a workspace's repository token; it is asked again", "workspace", ws.ID,
			"compute", cmp.ID, "repository", ws.Repository, "asked_again_in", wait, "error", err)

		st.refused, st.retryAt = false, now.Add(wait)

		return github.RepositoryToken{}, mintUndecided
	}
}

// recordRefusal records why ws runs without a token, or clears it, when the ledger
// says otherwise. Best effort: it is what the owner is shown, and decides nothing; the
// next pass writes it again while the ledger still says otherwise.
func (c *Controller) recordRefusal(ctx context.Context, ws workspace.Workspace, why workspace.TokenRefusal) {
	if ws.TokenRefusal == why {
		return
	}

	if err := c.alloc.SetWorkspaceTokenRefusal(ctx, ws.ID, why); err != nil {
		c.log.Warn("could not record why a workspace has no repository token; it is written again next pass",
			"workspace", ws.ID, "error", err)
	}
}

// revokeAll queues every live token of a compute for revocation and forgets them.
func (c *Controller) revokeAll(st *computeTokens, now time.Time) {
	for _, tok := range st.live {
		c.queueRevocation(tok, now)
	}

	st.live, st.delivered = nil, false
}

// queueRevocation puts a token on the revocation queue, asked at once.
func (c *Controller) queueRevocation(tok github.RepositoryToken, now time.Time) {
	c.revoking = append(c.revoking, pendingRevocation{tok: tok, nextTry: now})
}

// revokeQueued asks GitHub to revoke what is due on the queue, at most
// tokenRevokesAPass of them and each on a bounded context of its own, leaving the rest
// for later passes: a token not confirmed revoked is asked again after a wait that
// grows, and one that has expired is dropped, since GitHub no longer accepts it.
func (c *Controller) revokeQueued(ctx context.Context) {
	if c.access == nil || len(c.revoking) == 0 {
		return
	}

	now := c.now()
	asked := 0
	kept := c.revoking[:0]

	for _, p := range c.revoking {
		switch {
		case !now.Before(p.tok.ExpiresAt()):
			continue
		case asked >= tokenRevokesAPass || now.Before(p.nextTry) || ctx.Err() != nil:
			kept = append(kept, p)

			continue
		}

		asked++

		revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenRevokeBound)
		err := c.access.Revoke(revokeCtx, p.tok)

		cancel()

		if err != nil {
			p.tries++
			p.nextTry = now.Add(backoff(p.tries))

			c.log.Warn("could not revoke a workspace's repository token; it is asked again until it expires",
				"repository", p.tok.Repository, "expires", p.tok.ExpiresAt(), "asked_again_in", backoff(p.tries),
				"error", err)

			kept = append(kept, p)
		}
	}

	c.revoking = kept
}

// revokeUndelivered queues every token this process minted that was never proved
// delivered, and asks GitHub to revoke them: what a controller does as it stops, so a
// token minted for a start or a renewal it will never carry out does not live its hour.
func (c *Controller) revokeUndelivered(ctx context.Context) {
	now := c.now()

	for _, st := range c.tokens {
		if tok, ok := st.newest(); ok && !st.delivered {
			c.queueRevocation(tok, now)
			st.live = st.live[:len(st.live)-1]
		}
	}

	c.revokeQueued(ctx)
}

// forgetTokens revokes the tokens of every compute not in open: its VMM is gone, and a
// token its guest copied out must not outlive it.
func (c *Controller) forgetTokens(open map[string]bool) {
	now := c.now()

	for id, st := range c.tokens {
		if open[id] {
			continue
		}

		if c.access != nil {
			c.revokeAll(st, now)
		}

		delete(c.tokens, id)
	}
}

// startToken is what a workspace's start delivers: its repository token, minted now or
// one minted for this compute and not yet at its renewal point (a start asked again
// after a lost answer). ready false is a start that waits for its token, GitHub having
// not answered; a start whose owner GitHub's latest word refused goes ahead without one
// (#1001).
func (c *Controller) startToken(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	target nodeplane.WorkspaceTarget,
) ([]nodeapi.WorkspaceDelivery, bool) {
	if c.access == nil {
		// NOTHING HERE CAN MINT: no target has a workspaces App now.
		return nil, true
	}

	st := c.tokensOf(cmp.ID)

	if ws.OwnerID <= 0 || ws.OrganisationID <= 0 || ws.RepositoryID <= 0 {
		st.refused, st.refusal, st.known = true, workspace.TokenIDsUnrecorded, true
		c.recordRefusal(ctx, ws, workspace.TokenIDsUnrecorded)

		return nil, true
	}

	// A PROCESS BELOW THE TOKEN'S WIRE IS SENT NO START, so it is minted nothing that
	// could not be delivered.
	if target.Wire < nodeapi.VersionRepositoryToken {
		return nil, false
	}

	now := c.now()
	st.prune(now)

	if tok, ok := st.newest(); ok && now.Before(tok.RenewBy()) {
		return []nodeapi.WorkspaceDelivery{tokenDelivery(tok)}, true
	}

	if now.Before(st.retryAt) {
		// ONLY GITHUB'S LATEST WORD DECIDES: a refusal lets the start go ahead without a
		// token, and a mint GitHub has not answered makes it wait.
		return nil, st.refused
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
	st.delivered, st.refused, st.refusal, st.known = true, false, "", true
	c.recordRefusal(ctx, ws, "")
}

// renewTokens carries every running workspace's token one step further. It first
// revokes the tokens of every compute that has ended, by a read made now, so one proved
// gone earlier in this pass does not keep its token to the next; then a token due for
// renewal, or none known (a controller that started since), is minted, proving the
// owner again, and delivered; a token minted and not yet proved delivered is delivered
// again; an owner GitHub refused is proved again only after a wait. Last, it asks
// GitHub to revoke what is due on the queue.
func (c *Controller) renewTokens(ctx context.Context) error {
	open, err := c.alloc.OpenWorkspaceComputes(ctx)
	if err != nil {
		c.revokeQueued(ctx)

		return err
	}

	ids := make(map[string]bool, len(open))
	for idx := range open {
		ids[open[idx].ID] = true
	}

	c.forgetTokens(ids)

	var errs []error

	if c.access != nil {
		for idx := range open {
			cmp := &open[idx]
			if cmp.Kind != workspace.KindWorkspace || cmp.Phase != workspace.PhaseRunning {
				continue
			}

			if err := c.renewToken(ctx, *cmp); err != nil {
				errs = append(errs, fmt.Errorf("compute %s: %w", cmp.ID, err))
			}
		}
	}

	c.revokeQueued(ctx)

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

	st := c.tokensOf(cmp.ID)

	if ws.OwnerID <= 0 || ws.OrganisationID <= 0 || ws.RepositoryID <= 0 {
		st.refused, st.refusal, st.known = true, workspace.TokenIDsUnrecorded, true
		c.recordRefusal(ctx, ws, workspace.TokenIDsUnrecorded)

		return nil
	}

	// WHAT THE OWNER IS SHOWN FOLLOWS WHAT THIS PROCESS KNOWS, written again while the
	// ledger says otherwise, so a write that failed is not left standing for an hour.
	if st.known {
		c.recordRefusal(ctx, ws, st.refusal)
	}

	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok || target.Wire < nodeapi.VersionRepositoryToken {
		return nil
	}

	now := c.now()
	st.prune(now)

	newest, has := st.newest()

	switch {
	case has && st.delivered && now.Before(newest.RenewBy()):
		return nil
	case now.Before(st.retryAt):
		return nil
	}

	tok, minted := newest, false

	if !has || !now.Before(newest.RenewBy()) {
		next, outcome := c.mint(ctx, ws, cmp, st)
		if outcome != mintMinted {
			return nil
		}

		tok, minted = next, true
	}

	// UNDER THE CLAIM, AFTER THE MINT: a controller a successor replaced while GitHub was
	// asked hands no guest a token it minted since, and revokes it.
	if err := c.alloc.ConfirmComputeRunning(ctx, cmp.ID, cmp.Epoch); err != nil {
		if minted {
			c.queueRevocation(tok, now)
			st.live = st.live[:len(st.live)-1]
		}

		return fmt.Errorf("deliver %s's repository token: %w", ws.ID, err)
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
		st.failures++
		st.retryAt = now.Add(backoff(st.failures))

		return fmt.Errorf("deliver %s's repository token on %s: %w", ws.ID, cmp.Node, err)
	}

	st.delivered, st.refused, st.refusal, st.known = true, false, "", true
	st.retryAt, st.failures = time.Time{}, 0
	c.recordRefusal(ctx, ws, "")

	return nil
}

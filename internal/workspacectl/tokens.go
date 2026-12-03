package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/state"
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
// NOTHING HERE WAITS LONG ON GITHUB OR A NODE INSIDE A PASS: a mint and a delivery are
// each bounded, the renewals a pass starts are bounded by time and taken in turn across
// passes, and revocations are a queue asked a few at a time, due ones before any
// renewal, so a GitHub or a node that stalls delays tokens and never the reconciler.

const (
	// tokenRetry is how long a mint or a delivery GitHub or the node could not answer
	// first waits before it is asked again; each further failure doubles it, up to
	// tokenRefusedRetry, and never past a quarter of what the guest's token has left.
	tokenRetry = 30 * time.Second
	// tokenRefusedRetry is how long an owner GitHub refused, or an installation whose
	// grant was not the one asked, waits before it is proved again: neither changes
	// by being asked at once.
	tokenRefusedRetry = github.RepositoryTokenRenewal
	// tokenMintBound bounds one mint, its proof's reads included, and tokenDeliverBound
	// one delivery, which a lost answer leaves to be delivered again.
	tokenMintBound    = 90 * time.Second
	tokenDeliverBound = time.Minute
	// tokenRenewBudget bounds the renewals one pass starts, by the wall clock, across both
	// of its sweeps: what is left is taken first on the next pass. tokenStartBudget bounds the mints one pass's
	// starts wait on, the same way: a start past it waits for the next pass.
	tokenRenewBudget = 2 * time.Minute
	tokenStartBudget = 2 * time.Minute
	// tokenStartMinimum is the least of the allowance a start's mint is begun on: one cut
	// short by the pass rather than by GitHub would read as GitHub's failure.
	tokenStartMinimum = 10 * time.Second
	// tokenRevokeBound is how long one revocation billet starts itself is given, on a
	// context the pass's cancellation does not reach, and tokenRevokesAPass how many are
	// asked in one pass. tokenDrainBound bounds a stopping controller's last revocations,
	// all asked at once, tokenDrainWorkers at a time.
	tokenRevokeBound  = 10 * time.Second
	tokenRevokesAPass = 8
	// tokenConfirmBound bounds the claim's read after a node answered a delivery, on a
	// context a stopping controller's cancellation does not reach: the guest may already
	// hold the token, and only the ledger's word decides whether it is revoked.
	tokenConfirmBound = 10 * time.Second
	tokenDrainBound   = 15 * time.Second
	tokenDrainWorkers = 4
	// tokenUnknownCap bounds a failure's wait while no token is known delivered to the
	// guest: one a previous controller delivered may have as little as its renewal point
	// left.
	tokenUnknownCap = 5 * time.Minute
	// tokenSkew is how long past its expiry, by this clock, a token is still revoked
	// rather than forgotten: GitHub's clock may be this far behind, as Mint allows.
	tokenSkew = 5 * time.Minute
)

// liveToken is one token minted for a compute, and whether its delivery to the guest
// was proved: its start or its deliver answered OK under the claim.
type liveToken struct {
	tok       github.RepositoryToken
	delivered bool
}

// computeTokens is what this process knows of one workspace compute's tokens.
type computeTokens struct {
	// live is every token minted for the compute that GitHub may still accept, newest
	// last: each may be in its guest, so each is revoked when the compute ends or its
	// owner is refused, and each undelivered one when the controller stops.
	live []liveToken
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
	// secretsSequence numbers the sets of secrets this process sent the compute, under
	// its claim's epoch; secretsCleared says the guest is proved to hold none, so a
	// refused owner's are removed once, and false for a guest this process has not heard
	// from, which may hold some; secretsUnreceived says its guest runs no receiver, and
	// was said so; withdrawAt is when a removal that failed is asked again (#1008).
	secretsSequence   int64
	secretsCleared    bool
	secretsUnreceived bool
	withdrawAt        time.Time
	// secretsRefusedWhole says the last set made for the compute was the empty set in
	// place of a union the rules refuse whole, which its owner is shown.
	secretsRefusedWhole bool
	// withdrawOwed says a refusal of the owner owes its guest the empty set: cleared only
	// once the guest is proved cleared or GitHub proves the owner again, never by an
	// answer GitHub did not give (#1008).
	withdrawOwed bool
	// seeded says withdrawOwed was read from the ledger's record of a refusal once, and
	// owedFromLedger that it is owed on that record alone, which a refusal the ledger
	// kept past a proof (its clear written only once a token is delivered) can be: such
	// a removal is sent only once GitHub has been asked again and has not proved the owner.
	seeded         bool
	owedFromLedger bool
	// provedAt is when GitHub last proved the owner of a compute that is handed no token,
	// which is proved without one on the token's own cadence (proveWithoutToken, #1191);
	// tokenUnsupported says its node answered that its guest's golden predates the token's
	// receiver, so no token is minted for it again.
	provedAt         time.Time
	tokenUnsupported bool
	// setOwed says GitHub proved the owner while the compute's node could carry no set (below
	// the secrets' wire), so the set its guest is owed was never sent: it is proved and sent
	// as soon as the node can carry one, never only at the next proof (#1380).
	setOwed bool
	// withdrawBlocked says the removal last asked was held only because the compute's node
	// was below the secrets' wire, so it is tried as soon as the node can carry it (#1380).
	withdrawBlocked bool
}

// pendingRevocation is a token GitHub has not confirmed revoked, asked again at
// nextTry until it does or the token expires.
type pendingRevocation struct {
	tok     github.RepositoryToken
	nextTry time.Time
	tries   int
}

// THE TOKENS' BOOKKEEPING RENDERS ITSELF WITHOUT A BEARER: fmt descends into an unexported
// field by reflection, past the token's own redaction, so each type that holds one, and
// the Controller that holds them, says only what it is. computeTokens is held by pointer
// alone, and renders on the pointer, as its other methods are.

func (liveToken) String() string {
	return "workspacectl.liveToken{[redacted]}"
}

func (liveToken) GoString() string {
	return "workspacectl.liveToken{[redacted]}"
}

func (liveToken) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, "workspacectl.liveToken{[redacted]}"); err != nil {
		return
	}
}

func (liveToken) LogValue() slog.Value {
	return slog.StringValue("workspacectl.liveToken{[redacted]}")
}

func (*computeTokens) String() string {
	return "workspacectl.computeTokens{[redacted]}"
}

func (*computeTokens) GoString() string {
	return "workspacectl.computeTokens{[redacted]}"
}

func (*computeTokens) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, "workspacectl.computeTokens{[redacted]}"); err != nil {
		return
	}
}

func (*computeTokens) LogValue() slog.Value {
	return slog.StringValue("workspacectl.computeTokens{[redacted]}")
}

func (pendingRevocation) String() string {
	return "workspacectl.pendingRevocation{[redacted]}"
}

func (pendingRevocation) GoString() string {
	return "workspacectl.pendingRevocation{[redacted]}"
}

func (pendingRevocation) Format(f fmt.State, _ rune) {
	if _, err := io.WriteString(f, "workspacectl.pendingRevocation{[redacted]}"); err != nil {
		return
	}
}

func (pendingRevocation) LogValue() slog.Value {
	return slog.StringValue("workspacectl.pendingRevocation{[redacted]}")
}

// newest is the newest live token, and whether there is one.
func (s *computeTokens) newest() (liveToken, bool) {
	if len(s.live) == 0 {
		return liveToken{}, false
	}

	return s.live[len(s.live)-1], true
}

// dropNewest forgets the newest token, which the caller has queued for revocation.
func (s *computeTokens) dropNewest() { s.live = s.live[:len(s.live)-1] }

// prune drops the tokens GitHub no longer accepts even on a clock tokenSkew behind
// this one, which nothing needs to revoke.
func (s *computeTokens) prune(now time.Time) {
	kept := s.live[:0]

	for _, lt := range s.live {
		if now.Before(lt.tok.ExpiresAt().Add(tokenSkew)) {
			kept = append(kept, lt)
		}
	}

	s.live = kept
}

// wait is how long the failures-th failure in a row waits: tokenRetry, doubled for each
// further one, never past tokenRefusedRetry, and capped by what the guest's token
// allows.
func (s *computeTokens) wait(now time.Time) time.Duration {
	return s.capped(now, backoff(s.failures))
}

// capped is wait, never past a quarter of what the newest token the guest was proved to
// hold has left (a renewal minted and not yet delivered is not the guest's), so a fault
// that clears is noticed before the guest's token runs out, and never under a second.
// With none known delivered (a controller that started since, whose guests hold tokens
// it never saw), or the guest's already expired, it is never past tokenUnknownCap.
func (s *computeTokens) capped(now time.Time, wait time.Duration) time.Duration {
	for _, lt := range slices.Backward(s.live) {
		if !lt.delivered {
			continue
		}

		if left := lt.tok.ExpiresAt().Sub(now); left > 0 {
			return min(wait, max(left/4, time.Second))
		}

		break
	}

	return min(wait, tokenUnknownCap)
}

// fenced says err is the ledger's word that the compute moved on or the claim was lost,
// as against a read that could not be made.
func fenced(err error) bool {
	return errors.Is(err, alloc.ErrFenced) || errors.Is(err, state.ErrLeadershipLost)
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

// scrubbed is a node's answer to a command that carried deliveries, every token they
// carried replaced: the node is not to quote one, and a backend's diagnostic that did
// would otherwise reach a log, an error or the ledger through the controller.
//
// EVERY VALUE IS REDACTED IN ONE PASS over the text as it came: a value replaced first
// would break up another it overlaps, and leave the rest of that one in the text.
func scrubbed(text string, deliveries nodeapi.WorkspaceDeliveries) string {
	var values []string

	for _, d := range deliveries {
		if d.Token != nil {
			if bearer := d.Token.Reveal(); bearer != "" {
				values = append(values, bearer)
			}
		}

		// A SECRET'S VALUE TOO, defence in depth: a node composes its own words, and a value
		// too short to tell from them is left, since replacing it would garble the text.
		if d.Secrets != nil {
			for _, e := range d.Secrets.Entries {
				if e.Value != nil && e.Value.Len() >= minScrubbed {
					values = append(values, string(e.Value.Reveal()))
				}
			}
		}

		// A HOME'S CREDENTIAL, the same way: an EFS home's session (#1176), and a cephfs
		// home's key (#1157), which a node that echoed it would put, still working, into the
		// log and the ledger's refusal.
		if d.Home != nil {
			var creds []*nodeapi.Credential

			if d.Home.EFS != nil {
				creds = append(creds, d.Home.EFS.SecretAccessKey, d.Home.EFS.SessionToken)
			}

			if d.Home.Ceph != nil {
				creds = append(creds, d.Home.Ceph.Key)
			}

			for _, c := range creds {
				if c != nil && len(c.Reveal()) >= minScrubbed {
					values = append(values, c.Reveal())
				}
			}
		}
	}

	return redactAll(text, values)
}

// redactAll replaces every byte of text any of values covers where it occurs, every
// occurrence found in the text as it came, so values that hold or overlap one another
// are redacted whole.
func redactAll(text string, values []string) string {
	covered := make([]bool, len(text))

	for _, v := range values {
		for at := 0; at <= len(text)-len(v); {
			i := strings.Index(text[at:], v)
			if i < 0 {
				break
			}

			for j := at + i; j < at+i+len(v); j++ {
				covered[j] = true
			}

			at += i + 1
		}
	}

	var b strings.Builder

	for i := range len(text) {
		if !covered[i] {
			b.WriteByte(text[i])

			continue
		}

		if i == 0 || !covered[i-1] {
			b.WriteString("[redacted]")
		}
	}

	return b.String()
}

// minScrubbed is the shortest value scrubbed from a node's words.
const minScrubbed = 8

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
// every live token and records why; anything else waits, longer each time. Every wait
// runs from when the answer came, never from when it was asked.
func (c *Controller) mint(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	st *computeTokens,
) (github.RepositoryToken, mintOutcome) {
	mintCtx, cancel := context.WithTimeout(ctx, tokenMintBound)
	defer cancel()

	tok, err := c.access.Mint(mintCtx, ws)
	now := c.now()

	// WHAT A REFUSED ANSWER CARRIED AND GITHUB DID NOT CONFIRM REVOKED is asked again
	// until it expires, whatever else came of the mint: it may reach more than was asked.
	if left, ok := errors.AsType[*github.UnrevokedTokens](err); ok {
		for _, unrevoked := range left.Tokens {
			c.queueRevocation(unrevoked, now)
		}
	}

	switch why := refusalOf(err); {
	case err == nil:
		st.live = append(st.live, liveToken{tok: tok})
		st.retryAt, st.failures = time.Time{}, 0

		// THE MINT PROVED THE OWNER NOW: a dispatched start's renewal, which reads the same
		// record, asks GitHub again only on the token's cadence from here (#1380).
		st.provedAt = now

		// GITHUB'S LATEST WORD IS NOW A PROOF: no refused owner's removal is owed or sent from
		// here, whether or not this token reaches the guest (#1008), and the ledger's
		// refusal is cleared at the proof, not at the token's delivery, so a successor
		// never takes a refusal this proof ended for one still standing.
		c.proved(ctx, ws, st)

		return tok, mintMinted
	case why != "":
		c.log.Warn("GitHub refused a workspace's owner a repository token; its VMM runs without one, and every "+
			"token it was given is revoked", "workspace", ws.ID, "compute", cmp.ID, "repository", ws.Repository,
			"reason", why.Describe(), "proved_again_in", tokenRefusedRetry)

		c.revokeAll(st, now)
		st.refused, st.refusal, st.known = true, why, true
		st.retryAt, st.failures, st.provedAt = now.Add(tokenRefusedRetry), 0, time.Time{}

		// THE REMOVAL IS OWED FROM THE REFUSAL ON (#1380), whichever path learned it and
		// whether or not a removal is sent in this pass: cleared only by one the guest's node
		// answered or by GitHub proving the owner again, never by a later answer GitHub did
		// not give.
		st.withdrawOwed, st.owedFromLedger = true, false
		c.recordRefusal(ctx, ws, why)

		return github.RepositoryToken{}, mintRefused
	case errors.Is(err, github.ErrScopeMismatch):
		// THE INSTALLATION'S CONFIGURATION, NOT A PASSING FAULT: asked again at once it
		// answers the same, so it backs off, and says so where an operator looks. The
		// owner was just proved, so the token the guest holds is kept.
		wait := max(st.capped(now, tokenRefusedRetry), tokenRetry)

		c.log.Error("GitHub minted a workspace's token with a grant other than the one repository and two "+
			"permissions asked; GitHub was asked to revoke it, the token the guest holds is kept, and the mint is "+
			"asked again later: check the workspaces App installation's repository selection",
			"workspace", ws.ID, "compute", cmp.ID, "repository", ws.Repository, "asked_again_in", wait,
			"error", err)

		// THE OWNER WAS PROVED all the same: nothing of a refusal stands.
		c.proved(ctx, ws, st)
		st.retryAt = now.Add(wait)

		return github.RepositoryToken{}, mintUndecided
	default:
		st.failures++
		wait := st.wait(now)

		c.log.Warn("could not mint a workspace's repository token; it is asked again", "workspace", ws.ID,
			"compute", cmp.ID, "repository", ws.Repository, "asked_again_in", wait, "error", err)

		st.refused, st.retryAt = false, now.Add(wait)

		return github.RepositoryToken{}, mintUndecided
	}
}

// proveWithoutToken is renewToken for a compute that is handed no token: a running one whose
// node is below the token's receiver's wire, or whose guest's golden predates the receiver
// (#1191), and every dispatched start at any wire (#1380). Its owner is proved again on the
// token's own cadence, as a mint would prove it, and nothing is minted. GitHub's refusal removes the guest's secrets, which carry no token, and a
// removal the ledger's record owes is sent when GitHub does not answer, as a mint's would
// be; a proof clears what a refusal owed, and hands a running guest its set when deliver
// says so (a dispatched start is handed nothing but a removal).
func (c *Controller) proveWithoutToken(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	target nodeplane.WorkspaceTarget, st *computeTokens, deliver bool,
) error {
	now := c.now()

	// A TOKEN A NODE BELOW THE RECEIVER'S WIRE MAY HOLD IS REVOKED: one a process before the
	// receiver was handed sits in its guest's metadata, which every process in it reads, and
	// none is renewed there anyway. One a node at the receiver's wire delivered before it
	// went back below it (a rollback) sat in the receiver: revoked all the same, deliberately,
	// since nothing here can tell the two apart.
	if target.Wire < nodeapi.VersionTokenReceiver && len(st.live) > 0 {
		c.revokeAll(st, now)
	}

	// A REFUSAL KNOWN: its removal is carried on, at its own pace, and asked at most once a
	// pass, whatever the proof below says. ONE THAT FAILS NEVER SKIPS A DUE PROOF (#1380): the
	// proof is asked all the same, a fresh one cancelling the debt and an unanswered one
	// keeping it, and the removal's failure is answered beside whatever the proof brings.
	withdrew := false

	var withdrawErr error

	if st.refused || (st.withdrawOwed && !st.owedFromLedger) {
		withdrawErr, withdrew = c.withdrawSecrets(ctx, ws, cmp, target, st), true

		// A REMOVAL TAKES TIME: a proof that came due meanwhile is asked, from now.
		now = c.now()
	}

	// A SET OWED SINCE A PROOF ITS NODE COULD NOT CARRY is due as soon as the node can carry
	// it, whatever the cadence says.
	setDue := deliver && st.setOwed && target.Wire >= nodeapi.VersionWorkspaceSecrets

	if now.Before(st.retryAt) || (!setDue && !st.provedAt.IsZero() &&
		now.Before(st.provedAt.Add(time.Hour-github.RepositoryTokenRenewal))) {
		return withdrawErr
	}

	proveCtx, cancel := context.WithTimeout(ctx, tokenMintBound)
	err := c.access.ProveOwner(proveCtx, ws.Repository, alloc.ProvedOwner{User: ws.OwnerID,
		Organisation: ws.OrganisationID, Repository: ws.RepositoryID})

	cancel()

	// ASKED AT now, ANSWERED AT done: the proof is as old as the asking, and a wait counts
	// from the answer, so a slow GitHub never spends its own backoff.
	done := c.now()

	switch why := refusalOf(err); {
	case err == nil:
		st.provedAt, st.retryAt = now, time.Time{}
		c.proved(ctx, ws, st)

		// A FRESH PROOF CANCELS THE REMOVAL (proved), so its earlier failure is no error.
		if !deliver {
			st.failures = 0

			return nil
		}

		// A NODE THAT CAN CARRY NO SET is owed it: sent once it can (setDue above).
		if c.secrets != nil && target.Wire < nodeapi.VersionWorkspaceSecrets {
			st.setOwed, st.failures = true, 0

			return nil
		}

		// THE SECRETS RIDE THE PROOF (#1008), as they ride a token's: GitHub proved the owner
		// just now, so the set its guest holds is replaced by the current one, alone, a change
		// to a secret reaching it on the token's cadence, and a guest once cleared for a
		// refusal given its set again. A deliver not answered is proved and sent again on
		// the backoff, never only at the next proof.
		//
		// THE FAILURES ARE RESET ONLY ONCE THE SET IS HANDED OVER, and the wait counts from the
		// deliver's answer, so a node that keeps failing is asked at a growing pace.
		if err := c.deliverSecretsAlone(ctx, ws, cmp, target, st); err != nil {
			after := c.now()
			st.failures++
			st.provedAt, st.retryAt = time.Time{}, after.Add(st.wait(after))

			return err
		}

		st.failures, st.setOwed = 0, false

		return nil
	case why != "":
		c.log.Warn("GitHub refused the owner of a workspace that is given no repository token; its secrets are "+
			"removed", "workspace", ws.ID, "compute", cmp.ID, "repository", ws.Repository,
			"reason", why.Describe(), "proved_again_in", tokenRefusedRetry)

		c.revokeAll(st, done)
		st.refused, st.refusal, st.known = true, why, true
		st.withdrawOwed, st.owedFromLedger = true, false
		st.provedAt, st.retryAt, st.failures = time.Time{}, done.Add(tokenRefusedRetry), 0
		c.recordRefusal(ctx, ws, why)

		if withdrew {
			return withdrawErr
		}

		return c.withdrawSecrets(ctx, ws, cmp, target, st)
	default:
		st.failures++
		wait := st.wait(done)

		// ONLY GITHUB'S LATEST WORD DECIDES, as a mint's: an earlier refusal no longer stands,
		// so nothing starts or stops on it, while the removal it owed goes on being carried
		// out (withdrawOwed, which withdrawSecrets set) until the guest is proved cleared.
		st.refused, st.retryAt = false, done.Add(wait)

		c.log.Warn("could not prove the owner of a workspace that is given no repository token; it is asked again",
			"workspace", ws.ID, "compute", cmp.ID, "repository", ws.Repository, "asked_again_in", wait, "error", err)

		// GITHUB DID NOT ANSWER: a removal the ledger's record owes is sent now, since
		// nothing has proved the owner since that refusal.
		if st.withdrawOwed && !withdrew {
			st.owedFromLedger = false

			return c.withdrawSecrets(ctx, ws, cmp, target, st)
		}

		return withdrawErr
	}
}

// deliverSecretsAlone hands a running workspace's guest its current set of secrets with no
// token, its owner proved by GitHub just now (proveWithoutToken): a node below the secrets'
// wire, or a controller with no secrets, is sent nothing. A deliver not answered is
// could-not-tell, the guest keeping what it holds, and the next proof sends again.
func (c *Controller) deliverSecretsAlone(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	target nodeplane.WorkspaceTarget, st *computeTokens,
) error {
	// UNDER THE CLAIM, ITS COMPUTE STILL RUNNING, before anything is read for it: a set is
	// handed only to a running guest by the controller that proved its owner.
	if err := c.alloc.ConfirmComputeRunning(ctx, cmp.ID, cmp.Epoch); err != nil {
		return fmt.Errorf("deliver %s's secrets: %w", ws.ID, err)
	}

	d, ready := c.secretsDelivery(ctx, ws, target, st, true)

	switch {
	case !ready:
		// A SET THAT CANNOT BE MADE NOW is asked again on the backoff, never left until the
		// next proof.
		return fmt.Errorf("deliver %s's secrets: its set cannot be made now", ws.ID)
	case d == nil:
		return nil
	}

	deliveries := nodeapi.WorkspaceDeliveries{*d}

	res, err := c.deliver(ctx, ws, cmp, deliveries)
	if err == nil && !res.OK {
		err = errors.New(scrubbed(res.Error, deliveries))
	}

	if err != nil {
		return fmt.Errorf("deliver %s's secrets to its guest, which is given no repository token: %w", ws.ID, err)
	}

	c.secretsDelivered(ctx, ws, cmp, st, deliveries, res.Workspace)

	return nil
}

// proved is GitHub's word that ws's owner may write: no removal is owed, and the
// ledger's refusal is cleared.
func (c *Controller) proved(ctx context.Context, ws workspace.Workspace, st *computeTokens) {
	st.refused, st.withdrawOwed, st.owedFromLedger = false, false, false
	st.refusal, st.known = "", true
	c.recordRefusal(ctx, ws, st.refusal)
}

// tokenUnheld records that the node answered that compute's guest's golden predates the
// token's receiver (#1191): the token at hand never reached it and is revoked, none is
// minted for it again, and its owner is proved without one. The mint that made the token
// proved the owner, so the ledger records no refusal: what a guest can hold is this
// process's alone, never the ledger's, whose every reason a controller before #1191 reads
// as a refusal that owes the guest's secrets their removal.
func (c *Controller) tokenUnheld(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	st *computeTokens,
) {
	now := c.now()

	// THE OWNER WAS LAST PROVED WHEN THE TOKEN AT HAND WAS MINTED, an hour before it expires,
	// never when its node answered; with none at hand, the owner is proved at the next pass.
	// THE MINT'S OWN RECORD FIRST (#1380), the token's expiry only when there is none.
	provedAt := st.provedAt

	if n := len(st.live); provedAt.IsZero() && n > 0 && !st.live[n-1].delivered {
		if minted := st.live[n-1].tok.ExpiresAt().Add(-time.Hour); minted.Before(now) {
			provedAt = minted
		}
	}

	// EVERY TOKEN IT WAS GIVEN IS REVOKED, delivered or not: a guest that holds no token in
	// its receiver could only have been given one in its metadata, by a node before #1191,
	// which every process in it reads.
	c.revokeAll(st, now)

	if !st.tokenUnsupported {
		c.log.Warn("a workspace's guest holds no repository token, its golden predating the token's receiver; it "+
			"runs without one; a workspace created from a golden built again holds one", "workspace", ws.ID,
			"compute", cmp.ID,
			"golden", ws.GoldenID)
	}

	st.tokenUnsupported, st.provedAt = true, provedAt
	st.refused, st.refusal, st.known = false, "", true
	c.recordRefusal(ctx, ws, st.refusal)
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

// recordSecretsRefusal records why ws holds none of its secrets, or clears it, when the
// ledger says otherwise: best effort, as recordRefusal is.
func (c *Controller) recordSecretsRefusal(ctx context.Context, ws workspace.Workspace, why workspace.SecretsRefusal) {
	if ws.SecretsRefusal == why {
		return
	}

	if err := c.alloc.SetWorkspaceSecretsRefusal(ctx, ws.ID, why); err != nil {
		c.log.Warn("could not record why a workspace holds none of its secrets; it is written again next time",
			"workspace", ws.ID, "error", err)
	}
}

// revokeAll queues every live token of a compute for revocation and forgets them.
func (c *Controller) revokeAll(st *computeTokens, now time.Time) {
	for _, lt := range st.live {
		c.queueRevocation(lt.tok, now)
	}

	st.live = nil
}

// queueRevocation puts a token on the revocation queue, asked at once.
func (c *Controller) queueRevocation(tok github.RepositoryToken, now time.Time) {
	c.revoking = append(c.revoking, pendingRevocation{tok: tok, nextTry: now})
}

// revokeQueued asks GitHub to revoke what is due on the queue, at most
// tokenRevokesAPass of them and each on a bounded context of its own, leaving the rest
// for later passes: a token not confirmed revoked is asked again after a wait that
// grows, and one GitHub no longer accepts, even on a clock tokenSkew behind, is dropped.
func (c *Controller) revokeQueued(ctx context.Context) {
	if c.access == nil || len(c.revoking) == 0 {
		return
	}

	now := c.now()
	kept := c.revoking[:0]

	for _, p := range c.revoking {
		switch {
		case !now.Before(p.tok.ExpiresAt().Add(tokenSkew)):
			continue
		case c.revokesLeft <= 0 || now.Before(p.nextTry) || ctx.Err() != nil:
			kept = append(kept, p)

			continue
		}

		c.revokesLeft--

		revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenRevokeBound)
		err := c.access.Revoke(revokeCtx, p.tok)

		cancel()

		if err != nil {
			p.tries++
			p.nextTry = c.now().Add(backoff(p.tries))

			c.log.Warn("could not revoke a workspace's repository token; it is asked again until it expires",
				"repository", p.tok.Repository, "expires", p.tok.ExpiresAt(), "asked_again_in", backoff(p.tries),
				"error", err)

			kept = append(kept, p)
		}
	}

	c.revoking = kept
}

// drainRevocations asks GitHub to revoke everything on the queue that it may still
// accept, every entry at once whatever its wait, tokenDrainWorkers at a time, within
// tokenDrainBound: what a stopping controller does, since no later pass of its own will.
// It says how many it could not confirm.
func (c *Controller) drainRevocations(ctx context.Context) {
	if c.access == nil || len(c.revoking) == 0 {
		return
	}

	now := c.now()
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenDrainBound)
	defer cancel()

	// THE BOUND IS SHARED BY EVERY WAVE OF THE QUEUE, so revocations that stall at its head
	// leave each later one a request of its own, down to a second each: below that a
	// healthy GitHub's round trip would fail every attempt. A queue of more than sixty that
	// all stall leaves its tail unasked (#1120).
	asked := 0

	for _, p := range c.revoking {
		if now.Before(p.tok.ExpiresAt().Add(tokenSkew)) {
			asked++
		}
	}

	attemptBound := tokenRevokeBound
	if waves := (asked + tokenDrainWorkers - 1) / tokenDrainWorkers; waves > 1 {
		attemptBound = min(attemptBound, max(tokenDrainBound/time.Duration(waves), time.Second))
	}

	work := make(chan github.RepositoryToken)

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		unknown int
	)

	for range tokenDrainWorkers {
		wg.Go(func() {
			for tok := range work {
				attempt, done := context.WithTimeout(drainCtx, attemptBound)
				err := c.access.Revoke(attempt, tok)

				done()

				if err != nil {
					mu.Lock()
					unknown++
					mu.Unlock()
				}
			}
		})
	}

	for _, p := range c.revoking {
		if !now.Before(p.tok.ExpiresAt().Add(tokenSkew)) {
			continue
		}

		select {
		case work <- p.tok:
		case <-drainCtx.Done():
			mu.Lock()
			unknown++
			mu.Unlock()
		}
	}

	close(work)
	wg.Wait()

	c.revoking = nil

	if unknown > 0 {
		c.log.Warn("a stopping controller could not confirm every revocation; those tokens may live out their "+
			"hour", "unconfirmed", unknown)
	}
}

// revokeUndelivered queues every token this process minted and never proved delivered,
// and drains the queue: what a controller does as it stops, so a token minted for a
// start or a renewal it will never carry out, and every revocation it still owed, is
// asked of GitHub before it goes.
func (c *Controller) revokeUndelivered(ctx context.Context) {
	now := c.now()

	for _, st := range c.tokens {
		kept := st.live[:0]

		for _, lt := range st.live {
			if lt.delivered {
				kept = append(kept, lt)

				continue
			}

			c.queueRevocation(lt.tok, now)
		}

		st.live = kept
	}

	c.drainRevocations(ctx)
}

// forgetTokens revokes the tokens of every compute not in open: its VMM is gone, and a
// token its guest copied out must not outlive it.
func (c *Controller) forgetTokens(open map[string]bool) {
	now := c.now()

	for id := range c.heldDispatched {
		if !open[id] {
			delete(c.heldDispatched, id)
		}
	}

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

// hasIDs says ws's owner was recorded by GitHub's ids, so a mint can prove them.
func hasIDs(ws workspace.Workspace) bool {
	return ws.OwnerID > 0 && ws.OrganisationID > 0 && ws.RepositoryID > 0
}

// startToken is what a workspace's start delivers: its repository token, minted now or
// one minted for this compute and not yet at its renewal point (a start asked again
// after a lost answer). ready false is a start that waits for its token, GitHub having
// not answered, or nothing here able to ask it; a start whose owner GitHub's latest word
// refused goes ahead without one, and so does one whose owner was never recorded by
// GitHub's ids, whom nothing can prove (#1001).
func (c *Controller) startToken(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	target nodeplane.WorkspaceTarget,
) (nodeapi.WorkspaceDeliveries, bool) {
	// A PROCESS BELOW THE TOKEN'S WIRE IS SENT NO START, with a token or without: the plane
	// refuses every workspace start below it, so none is recorded as dispatched, and
	// nothing is minted that could not be delivered. The token's wire is the receiver's
	// (#1191): a process below it would merge the token into the guest's metadata.
	//
	// ONE WHOSE START MAY HAVE REACHED THE NODE ALREADY (an answer lost, the node gone back
	// below the receiver's wire since) has its owner proved by the renewal, whatever becomes
	// of its start (renewTokens).
	if target.Wire < nodeapi.VersionTokenReceiver {
		return nil, false
	}

	if !hasIDs(ws) {
		if c.access != nil {
			st := c.tokensOf(cmp.ID)
			st.refused, st.refusal, st.known = true, workspace.TokenIDsUnrecorded, true
			c.recordRefusal(ctx, ws, workspace.TokenIDsUnrecorded)
		}

		return nil, true
	}

	// AN OWNER RECORDED BY GITHUB'S IDS IS STARTED ONLY ON GITHUB'S WORD: with no
	// workspaces App left to ask, as with one GitHub does not answer, the start waits.
	if c.access == nil {
		return nil, false
	}

	st := c.tokensOf(cmp.ID)

	// A VMM ITS NODE SAID HOLDS NO TOKEN (#1191), asked to start again (a resume whose answer
	// was lost), is still minted one: the mint is what proves its owner, which the start's
	// set rides, and its node answers token_unsupported again, which revokes it.
	now := c.now()
	st.prune(now)

	if lt, ok := st.newest(); ok && now.Before(lt.tok.RenewBy()) {
		return nodeapi.WorkspaceDeliveries{tokenDelivery(lt.tok)}, true
	}

	if now.Before(st.retryAt) {
		// ONLY GITHUB'S LATEST WORD DECIDES: a refusal lets the start go ahead without a
		// token, and a mint GitHub has not answered makes it wait.
		return nil, st.refused
	}

	// A PASS THAT HAS WAITED ITS WHOLE ALLOWANCE ON STARTS' MINTS ASKS NO MORE: this start
	// waits for the next pass, and the renewals after it run on time.
	if tokenStartBudget-c.startMints < tokenStartMinimum {
		return nil, false
	}

	// AND A MINT BEGUN NEAR ITS END IS BOUNDED BY WHAT IS LEFT OF IT.
	allowed, cancel := context.WithTimeout(ctx, tokenStartBudget-c.startMints)
	began := time.Now()
	tok, outcome := c.mint(allowed, ws, cmp, st)
	c.startMints += time.Since(began)

	cancel()

	switch outcome {
	case mintMinted:
		return nodeapi.WorkspaceDeliveries{tokenDelivery(tok)}, true
	case mintRefused:
		return nil, true
	default:
		return nil, false
	}
}

// startedWithToken records that a start carrying deliveries was answered OK with res:
// its token is in the guest, and its workspace runs with one, and its secrets are
// recorded as the answer says.
func (c *Controller) startedWithToken(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	deliveries nodeapi.WorkspaceDeliveries, res *nodeapi.WorkspaceResult,
) {
	if len(deliveries) == 0 {
		return
	}

	st := c.tokensOf(cmp.ID)
	c.secretsDelivered(ctx, ws, cmp, st, deliveries, res)

	// A GUEST THAT CANNOT HOLD THE TOKEN (#1191): what else the start carried reached it. Read
	// only from a start that carried one: a node's word on a start without one changes nothing.
	if res != nil && res.TokenUnsupported && deliveries.Has(nodeapi.DeliveryRepositoryToken) {
		c.tokenUnheld(ctx, ws, cmp, st)

		return
	}

	for _, d := range deliveries {
		if d.Kind != nodeapi.DeliveryRepositoryToken || d.Token == nil {
			continue
		}

		if n := len(st.live); n > 0 && st.live[n-1].tok.Bearer() == d.Token.Reveal() {
			st.live[n-1].delivered = true
		}

		st.refused, st.refusal, st.known = false, "", true
		c.recordRefusal(ctx, ws, "")
	}
}

// deliver hands a running workspace's guest what deliveries carry, bounded.
func (c *Controller) deliver(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute,
	deliveries nodeapi.WorkspaceDeliveries,
) (nodeapi.CommandResult, error) {
	deliverCtx, cancel := context.WithTimeout(ctx, tokenDeliverBound)
	defer cancel()

	res, _, err := c.Ask(deliverCtx, cmp.Node, nodeapi.CommandWorkspaceDeliver, nodeapi.WorkspaceCommand{
		Compute: cmp.ID, Provider: cmp.Provider, Workspace: ws.ID, Repository: ws.Repository,
		Deliveries: deliveries,
	}, nodeplane.WorkspaceDispatch{Provider: cmp.Provider, MinWire: deliveryWire(deliveries)})

	return res, err
}

// deliveryWire is the oldest wire a command carrying deliveries goes to: the receiver's
// for one that carries a token (#1191), the secrets' for one that carries a set, and the
// token's otherwise.
func deliveryWire(deliveries nodeapi.WorkspaceDeliveries) int {
	wire := nodeapi.VersionRepositoryToken

	if deliveries.Has(nodeapi.DeliveryWorkspaceSecrets) {
		wire = max(wire, nodeapi.VersionWorkspaceSecrets)
	}

	if deliveries.Has(nodeapi.DeliveryRepositoryToken) {
		wire = max(wire, nodeapi.VersionTokenReceiver)
	}

	return wire
}

// renewTokens carries every workspace compute's tokens one step further. It first
// revokes the tokens of every compute that has ended, by a read made now, so one proved
// gone earlier in this pass does not keep its token to the next, and of every compute
// stopping, which never runs again; asks GitHub to revoke what is due; then, within a
// time budget and taking the computes in turn across passes, renews each running
// workspace's token: one due for renewal, or none known (a controller that started
// since), is minted, proving the owner again, and delivered; one minted and not yet
// proved delivered is delivered again; an owner GitHub refused is proved again only
// after a wait. Last, it asks GitHub to revoke what the renewals queued.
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

	now := c.now()

	// RUNNING COMPUTES FIRST in the rotation's order, dispatched starts after them, so a
	// stalled GitHub spends a pass's allowance on running guests' tokens before on starts
	// whose answers were lost.
	var running, dispatched []workspace.Compute

	for idx := range open {
		cmp := &open[idx]

		switch {
		case cmp.Kind != workspace.KindWorkspace:
		case cmp.Phase == workspace.PhaseStopping:
			// A VMM BEING STOPPED NEVER RUNS AGAIN, and its guest may outlive the stop for
			// as long as its node takes to answer.
			if st, ok := c.tokens[cmp.ID]; ok && c.access != nil {
				c.revokeAll(st, now)
			}
		case cmp.Phase == workspace.PhaseRunning:
			running = append(running, *cmp)
		case cmp.Phase == workspace.PhaseLaunching:
			// A DISPATCHED START (#1380): its start was sent, so its guest may hold what the
			// start carried, whatever became of the answer, and whatever its node speaks now.
			// Its owner is proved in this rotation, on its allowance, and a removal it is owed is
			// sent from here, never from whether its start can be sent again. Every launching
			// compute is taken, a controller that started since included: one that knows
			// nothing of what was sent assumes a set was, so it can owe one removal too many,
			// never one too few.
			dispatched = append(dispatched, *cmp)
		}
	}

	c.revokeQueued(ctx)

	var errs []error

	// A REMOVAL A DISPATCHED START IS OWED IS CARRIED BEFORE ANY GITHUB-PACED RENEWAL (#1380):
	// it asks GitHub nothing, so no allowance a stalled GitHub spends on running guests'
	// tokens holds a refused owner's secrets in a guest.
	for _, cmp := range dispatched {
		if err := c.carryOwedRemoval(ctx, cmp); err != nil {
			errs = append(errs, fmt.Errorf("compute %s: %w", cmp.ID, err))
		}
	}

	if c.access != nil {
		// EVERY RUNNING COMPUTE BEFORE ANY DISPATCHED START, each list from a cursor of its
		// own: a stalled GitHub spends the allowance on running guests' tokens first, and a
		// dispatched start never takes a running one's turn on the next pass.
		errs = append(errs, c.renewRotation(ctx, running, &c.renewNext)...)
		errs = append(errs, c.renewRotation(ctx, dispatched, &c.dispatchedNext)...)
	}

	c.revokeQueued(ctx)

	return errors.Join(errs...)
}

// renewToken is renewTokens for one running workspace compute, or one whose start was sent
// (a dispatched start, #1380).
func (c *Controller) renewToken(ctx context.Context, cmp workspace.Compute) error {
	ws, err := c.alloc.Workspace(ctx, cmp.WorkspaceID)
	if err != nil {
		return err
	}

	st := c.tokensOf(cmp.ID)

	// ONLY A RUNNING OR STARTING WORKSPACE'S CURRENT VMM KEEPS ITS TOKENS: one suspending,
	// being destroyed, needing recovery or superseded is about to end, or is no
	// workspace's, and its guest gives up what it holds now rather than when its end is
	// proved. A starting one is given its token by its start.
	switch {
	case ws.CurrentCompute != cmp.ID ||
		(ws.State != workspace.StateRunning && ws.State != workspace.StateCreating &&
			ws.State != workspace.StateResuming):
		c.revokeAll(st, c.now())

		return nil
	case ws.State != workspace.StateRunning && cmp.Phase != workspace.PhaseLaunching:
		return nil
	case ws.State == workspace.StateRunning && (ws.Request == workspace.RequestSuspend ||
		(ws.Request == workspace.RequestDestroy && !ws.RequestGuarded)):
		// A SUSPEND OR A DESTROY ASKED FOR AND NOT YET BEGUN: the VMM is about to stop, and
		// is minted and handed nothing new; its tokens go when the request begins. NOT A
		// REMOVAL ITS OWNER ASKED WITHOUT DISCARD (#1039), which its checkout may refuse when
		// it is carried out, the workspace running on: until it is begun, the workspace's
		// access is kept up as any running one's, an owner GitHub refused losing it.
		return nil
	}

	if !hasIDs(ws) {
		st.refused, st.refusal, st.known = true, workspace.TokenIDsUnrecorded, true
		c.recordRefusal(ctx, ws, workspace.TokenIDsUnrecorded)

		return nil
	}

	// WHAT THE OWNER IS SHOWN FOLLOWS WHAT THIS PROCESS KNOWS, written again while the
	// ledger says otherwise, so a write that failed is not left standing for an hour.
	if st.known {
		c.recordRefusal(ctx, ws, st.refusal)
	}

	// A RUNNING GUEST ON A NODE A VERSION OR TWO BEHIND IS STILL HANDED WHAT CARRIES NO TOKEN:
	// a removal of its secrets, on the secrets' own wire (secretsDelivery). Its token waits
	// for the receiver's wire, below.
	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok || target.Wire < nodeapi.VersionStartOnStore {
		return nil
	}

	// A REFUSAL THE LEDGER RECORDS IS OWED ITS REMOVAL BY A CONTROLLER THAT STARTED SINCE,
	// which knows nothing of its own of what the guest holds: it is cleared only by GitHub
	// proving the owner again or the guest proved cleared.
	if !st.seeded {
		st.seeded = true

		if ws.TokenRefusal != "" && !st.known {
			st.withdrawOwed, st.owedFromLedger = true, true
		}
	}

	// A DISPATCHED START NOT KNOWN RUNNING (#1380) is proved here at any wire, on the token's
	// cadence counted from its start's mint, and handed nothing but a removal: its start,
	// asked again, is what hands it a token and a set.
	launching := ws.State != workspace.StateRunning
	if launching {
		return c.proveWithoutToken(ctx, ws, cmp, target, st, false)
	}

	// A RUNNING GUEST ON A NODE BELOW THE RECEIVER'S WIRE IS MINTED AND HANDED NO TOKEN until
	// that node is upgraded (#1191): its process would merge the token into the guest's
	// metadata, which every process in the guest reads, so it goes without, and its token's
	// hour runs out. NOR IS ONE WHOSE GOLDEN PREDATES THE RECEIVER, as its node answered,
	// for as long as it runs. Its owner is still proved on the token's cadence, without a
	// token, so one GitHub refuses keeps no secrets there (proveWithoutToken).
	if target.Wire < nodeapi.VersionTokenReceiver || st.tokenUnsupported {
		return c.proveWithoutToken(ctx, ws, cmp, target, st, true)
	}

	// AN OWNER GITHUB'S LATEST WORD REFUSED KEEPS NO SECRETS (#1008): removed until its
	// guest is proved cleared, at a pace of its own, whatever GitHub answers meanwhile short
	// of proving the owner again. One owed on the ledger's record alone waits for GitHub to
	// be asked first, below.
	if st.refused || (st.withdrawOwed && !st.owedFromLedger) {
		if err := c.withdrawSecrets(ctx, ws, cmp, target, st); err != nil {
			return err
		}
	}

	now := c.now()
	st.prune(now)

	newest, has := st.newest()

	switch {
	case has && newest.delivered && now.Before(newest.tok.RenewBy()):
		return nil
	case now.Before(st.retryAt):
		return nil
	}

	// THE TOKEN AT HAND IS NEVER ONE PROVED DELIVERED: one minted now, or the newest, minted
	// and delivered whether or not it was taken, and still before its renewal point.
	tok := newest.tok

	if !has || !now.Before(newest.tok.RenewBy()) {
		next, outcome := c.mint(ctx, ws, cmp, st)

		switch outcome {
		case mintMinted:
		case mintRefused:
			return c.withdrawSecrets(ctx, ws, cmp, target, st)
		default:
			// GITHUB DID NOT ANSWER: a removal the ledger's record owes is sent now, since
			// nothing has proved the owner since that refusal.
			if st.withdrawOwed {
				st.owedFromLedger = false

				return c.withdrawSecrets(ctx, ws, cmp, target, st)
			}

			return nil
		}

		tok = next
	}

	// UNDER THE CLAIM, AFTER THE MINT: a controller a successor replaced while GitHub was
	// asked hands no guest a token it minted since, and revokes it. A read that could not
	// be made decides nothing: the token stays live, undelivered, and is delivered again.
	if err := c.alloc.ConfirmComputeRunning(ctx, cmp.ID, cmp.Epoch); err != nil {
		switch {
		case errors.Is(err, alloc.ErrFenced):
			// THE COMPUTE MOVED ON: no token of it is a running guest's any more.
			c.revokeAll(st, c.now())
		case fenced(err):
			// THE CLAIM LOST: the token at hand, never delivered, is revoked whichever pass
			// minted it; one delivered before stays the guest's.
			c.queueRevocation(tok, c.now())
			st.dropNewest()
		}

		st.failures++
		st.retryAt = c.now().Add(st.wait(c.now()))

		return fmt.Errorf("deliver %s's repository token: %w", ws.ID, err)
	}

	// THE SECRETS RIDE THE TOKEN (#1008): GitHub proved the owner may write when this token
	// was minted, within its renewal period, so the set goes with it; a set that cannot be
	// made now leaves the token to go alone, and the guest keeps the set it holds.
	deliveries := nodeapi.WorkspaceDeliveries{tokenDelivery(tok)}

	d, setReady := c.secretsDelivery(ctx, ws, target, st, true)
	if setReady && d != nil {
		deliveries = append(deliveries, *d)
	}

	res, err := c.deliver(ctx, ws, cmp, deliveries)
	if err == nil && !res.OK {
		err = errors.New(scrubbed(res.Error, deliveries))

		// A TOKEN ITS GUEST CANNOT HOLD IS SAID WHATEVER BECAME OF THE SET (#1191): the token is
		// revoked and never minted for this VMM again, and the set that was not answered is
		// proved and sent again on the backoff below, never only at the token's cadence.
		if res.Workspace != nil && res.Workspace.TokenUnsupported {
			c.tokenUnheld(ctx, ws, cmp, st)
			st.provedAt = time.Time{}
		}
	}

	if err != nil {
		// COULD-NOT-TELL: the token may be in the guest, so it stays live, and it is
		// delivered again, not minted again, while it is before its renewal point. THE SET IT
		// CARRIED MAY NOT HAVE ARRIVED EITHER: a node that goes below the receiver's wire next
		// proves the owner, and sends the set, at once rather than at its mint's cadence.
		st.failures++
		st.retryAt, st.provedAt = c.now().Add(st.wait(c.now())), time.Time{}

		return fmt.Errorf("deliver %s's repository token on %s: %w", ws.ID, cmp.Node, err)
	}

	// AND STILL UNDER THE CLAIM ONCE THE NODE ANSWERED: a successor that took the claim,
	// or a stop begun, while the node held the command finds the token revoked. A read
	// that could not be made decides nothing: the token, which the guest may hold, stays
	// live and undelivered, and is delivered again and confirmed again.
	confirmCtx, done := context.WithTimeout(context.WithoutCancel(ctx), tokenConfirmBound)
	err = c.alloc.ConfirmComputeRunning(confirmCtx, cmp.ID, cmp.Epoch)

	done()

	if err != nil {
		st.failures++
		st.retryAt = c.now().Add(st.wait(c.now()))

		if !fenced(err) {
			return fmt.Errorf("confirm %s's compute after its repository token was delivered: %w", ws.ID, err)
		}

		if errors.Is(err, alloc.ErrFenced) {
			// THE COMPUTE MOVED ON: no token of it is a running guest's any more.
			c.revokeAll(st, c.now())
		} else {
			c.queueRevocation(tok, c.now())
			st.dropNewest()
		}

		return fmt.Errorf("the delivery of %s's repository token was answered after its claim or its compute "+
			"moved on, so it is revoked: %w", ws.ID, err)
	}

	// A GUEST THAT CANNOT HOLD THE TOKEN (#1191): what else the deliver carried reached it,
	// and is recorded; the token did not.
	if res.Workspace != nil && res.Workspace.TokenUnsupported {
		st.retryAt, st.failures, st.withdrawOwed = time.Time{}, 0, false
		c.secretsDelivered(ctx, ws, cmp, st, deliveries, res.Workspace)
		c.tokenUnheld(ctx, ws, cmp, st)

		// A SET THAT COULD NOT BE MADE BESIDE IT is proved and made again on the backoff,
		// never left until the token's cadence counted from its mint.
		if !setReady {
			now := c.now()
			st.failures++
			st.provedAt, st.retryAt = time.Time{}, now.Add(st.wait(now))
		}

		return nil
	}

	st.live[len(st.live)-1].delivered = true
	st.refused, st.refusal, st.known = false, "", true
	st.retryAt, st.failures = time.Time{}, 0
	c.recordRefusal(ctx, ws, "")
	c.secretsDelivered(ctx, ws, cmp, st, deliveries, res.Workspace)

	// THE OWNER PROVED AGAIN: nothing is owed, whether a set rode with the token or the
	// guest keeps the one it holds.
	st.withdrawOwed = false

	return nil
}

// renewRotation renews computes from *next, as far as the pass's one allowance, shared by
// both of its sweeps and both lists, reaches: what it does not reach is taken first on the
// next pass.
func (c *Controller) renewRotation(ctx context.Context, computes []workspace.Compute, next *int) []error {
	if len(computes) == 0 {
		return nil
	}

	var errs []error

	first := *next % len(computes)

	for i := range computes {
		if c.renewSpent > tokenRenewBudget {
			*next = (first + i) % len(computes)

			break
		}

		cmp := computes[(first+i)%len(computes)]
		began := time.Now()
		err := c.renewToken(ctx, cmp)
		c.renewSpent += time.Since(began)

		if err != nil {
			errs = append(errs, fmt.Errorf("compute %s: %w", cmp.ID, err))
		}
	}

	return errs
}

// carryOwedRemoval sends a dispatched start the removal of its secrets a refusal this
// process knows of owes it (refused, or owed and not on the ledger's word alone, which waits
// for GitHub to be asked), at the removal's own pace: a node call, never a GitHub one. A
// compute this process knows nothing of, or that is no longer its workspace's current one,
// is left to the renewal.
func (c *Controller) carryOwedRemoval(ctx context.Context, cmp workspace.Compute) error {
	st, known := c.tokens[cmp.ID]
	if !known || !(st.refused || (st.withdrawOwed && !st.owedFromLedger)) {
		return nil
	}

	target, ok := c.wire.WorkspaceTargetOf(cmp.Node)
	if !ok || target.Wire < nodeapi.VersionStartOnStore {
		return nil
	}

	ws, err := c.alloc.Workspace(ctx, cmp.WorkspaceID)
	if err != nil || ws.CurrentCompute != cmp.ID {
		return err
	}

	return c.withdrawSecrets(ctx, ws, cmp, target, st)
}

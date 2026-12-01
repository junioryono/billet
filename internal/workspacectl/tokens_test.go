package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/workspace"
)

// A FAULT THAT PERSISTS WAITS LONGER EACH TIME, BUT NEVER PAST A QUARTER OF WHAT THE
// GUEST'S TOKEN HAS LEFT (#1001): a fault that clears is noticed before that token runs
// out, and with no token in the guest the wait grows to the renewal's twenty minutes.
func TestARepeatedFaultWaitsNoLongerThanTheGuestsTokenAllows(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	for failures, want := range map[int]time.Duration{
		1: 30 * time.Second, 2: time.Minute, 3: 2 * time.Minute, 5: 8 * time.Minute, 9: 20 * time.Minute,
	} {
		if got := (&computeTokens{failures: failures}).wait(now); got != want {
			t.Errorf("with no token in the guest, failure %d waits %s, want %s", failures, got, want)
		}
	}

	// TWENTY MINUTES LEFT, AT ITS RENEWAL POINT: no wait past five.
	held := &computeTokens{failures: 9, live: []liveToken{{
		tok:       github.NewRepositoryToken("ghs_held", now.Add(20*time.Minute), 7777, "acme/web"),
		delivered: true,
	}}}

	if got := held.wait(now); got != 5*time.Minute {
		t.Errorf("with twenty minutes left on the guest's token, a ninth failure waits %s, want 5m", got)
	}

	// AND NEVER LESS THAN THE FIRST WAIT, however little is left.
	held.live[0].tok = github.NewRepositoryToken("ghs_held", now.Add(time.Minute), 7777, "acme/web")

	if got := held.wait(now); got != tokenRetry {
		t.Errorf("with a minute left, a failure waits %s, want %s", got, tokenRetry)
	}

	// A RENEWAL MINTED AND NOT DELIVERED IS NOT THE GUEST'S: the cap is what the token
	// before it, which the guest holds, has left.
	renewing := &computeTokens{failures: 9, live: []liveToken{
		{tok: github.NewRepositoryToken("ghs_held", now.Add(20*time.Minute), 7777, "acme/web"), delivered: true},
		{tok: github.NewRepositoryToken("ghs_renewal", now.Add(time.Hour), 7777, "acme/web")},
	}}

	if got := renewing.wait(now); got != 5*time.Minute {
		t.Errorf("with an undelivered renewal behind a token with twenty minutes left, a ninth failure waits %s, "+
			"want 5m", got)
	}
}

// ONLY THE LEDGER'S WORD THAT THE COMPUTE MOVED ON OR THE CLAIM WAS LOST REVOKES A TOKEN A
// NODE TOOK: a read that could not be made is could-not-tell.
func TestOnlyALedgerVerdictIsAFence(t *testing.T) {
	t.Parallel()

	for err, want := range map[error]bool{
		fmt.Errorf("confirm: %w", alloc.ErrFenced):          true,
		fmt.Errorf("confirm: %w", state.ErrLeadershipLost):  true,
		fmt.Errorf("confirm: %w", context.Canceled):         false,
		fmt.Errorf("confirm: %w", context.DeadlineExceeded): false,
		errors.New("database is locked"):                    false,
	} {
		if got := fenced(err); got != want {
			t.Errorf("fenced(%v) = %t, want %t", err, got, want)
		}
	}
}

// revokingAccess records every revocation it is asked; nothing else of it is reached.
type revokingAccess struct {
	WriteAccess

	mu      sync.Mutex
	revoked []string
}

func (r *revokingAccess) Revoke(_ context.Context, tok github.RepositoryToken) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.revoked = append(r.revoked, tok.Bearer())

	return nil
}

// A TOKEN IS REVOKED, NOT FORGOTTEN, UNTIL GITHUB COULD NO LONGER ACCEPT IT ON A CLOCK
// BEHIND THIS ONE (#1001): Mint allows GitHub's clock five minutes either way, so a token
// this clock calls expired by less than that may still work, and is still revoked.
func TestATokenIsRevokedThroughTheClockSkew(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	access := &revokingAccess{}
	c := &Controller{Requests: &Requests{access: access}, log: slog.New(slog.DiscardHandler),
		now: func() time.Time { return now }, tokens: map[string]*computeTokens{}, revokesLeft: tokenRevokesAPass}

	justExpired := github.NewRepositoryToken("ghs_just-expired", now.Add(-time.Minute), 7777, "acme/web")
	longGone := github.NewRepositoryToken("ghs_long-gone", now.Add(-tokenSkew-time.Second), 7777, "acme/web")

	st := &computeTokens{live: []liveToken{{tok: justExpired}, {tok: longGone}}}
	st.prune(now)

	if len(st.live) != 1 || st.live[0].tok.Bearer() != "ghs_just-expired" {
		t.Fatalf("after the prune the compute holds %d tokens, want the one inside the skew", len(st.live))
	}

	c.tokens["c1"] = st
	c.forgetTokens(map[string]bool{})
	c.queueRevocation(longGone, now)
	c.revokeQueued(t.Context())

	if !slices.Equal(access.revoked, []string{"ghs_just-expired"}) {
		t.Errorf("the revocations asked were %q, want the token inside the skew and not the one past it",
			access.revoked)
	}
}

// mintingAccess counts the mints it is asked; nothing else of it is reached.
type mintingAccess struct {
	revokingAccess

	mints int
}

func (m *mintingAccess) Mint(context.Context, workspace.Workspace) (github.RepositoryToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.mints++

	return github.RepositoryToken{}, errors.New("github: not answered")
}

// A PASS THAT HAS WAITED ITS WHOLE ALLOWANCE ON STARTS' MINTS ASKS GITHUB NOTHING MORE FOR
// A START: the start waits for the next pass, and the renewals after it run on time.
func TestAPassPastItsStartAllowanceMintsNoMoreStarts(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	access := &mintingAccess{}
	c := &Controller{Requests: &Requests{access: access}, log: slog.New(slog.DiscardHandler),
		now: func() time.Time { return now }, tokens: map[string]*computeTokens{}}

	ws := workspace.Workspace{ID: "ws-1", Repository: "acme/web", OwnerID: 1, OrganisationID: 2, RepositoryID: 3}
	cmp := workspace.Compute{ID: "c1", WorkspaceID: ws.ID}
	target := nodeplane.WorkspaceTarget{Wire: nodeapi.VersionRepositoryToken}

	c.startMints = tokenStartBudget

	if deliveries, ready := c.startToken(t.Context(), ws, cmp, target); ready || len(deliveries) != 0 ||
		access.mints != 0 {
		t.Errorf("a start past the pass's allowance = %d deliveries, ready %t, %d mints; want it to wait unasked",
			len(deliveries), ready, access.mints)
	}

	c.startMints = tokenStartBudget - time.Second

	if _, ready := c.startToken(t.Context(), ws, cmp, target); ready || access.mints != 1 {
		t.Errorf("a start within the allowance = ready %t, %d mints; want it asked, and waiting on the answer",
			ready, access.mints)
	}
}

// THE TWO SWEEPS OF THE REVOCATION QUEUE IN A PASS SHARE ONE ALLOWANCE: a GitHub that
// stalls on each costs the pass at most tokenRevokesAPass bounded asks, not twice that.
func TestThePassesRevocationsShareOneAllowance(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	access := &revokingAccess{}
	c := &Controller{Requests: &Requests{access: access}, log: slog.New(slog.DiscardHandler),
		now: func() time.Time { return now }, tokens: map[string]*computeTokens{}, revokesLeft: 3}

	for i := range 5 {
		c.queueRevocation(github.NewRepositoryToken(fmt.Sprintf("ghs_%d", i), now.Add(time.Hour), 7777,
			"acme/web"), now)
	}

	c.revokeQueued(t.Context())
	c.revokeQueued(t.Context())

	if len(access.revoked) != 3 || len(c.revoking) != 2 {
		t.Errorf("two sweeps with an allowance of three asked %d and left %d queued, want 3 and 2",
			len(access.revoked), len(c.revoking))
	}
}

// A START FOR A HOST BELOW THE TOKEN'S WIRE WAITS, WHETHER OR NOT ITS OWNER WAS RECORDED BY
// GITHUB'S IDS: the plane refuses every workspace start below it, so it is never sent to
// be recorded as dispatched and refused.
func TestAStartBelowTheTokensWireWaitsWithOrWithoutIDs(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	access := &mintingAccess{}
	c := &Controller{Requests: &Requests{access: access}, log: slog.New(slog.DiscardHandler),
		now: func() time.Time { return now }, tokens: map[string]*computeTokens{}}

	below := nodeplane.WorkspaceTarget{Wire: nodeapi.VersionRepositoryToken - 1}

	for name, ws := range map[string]workspace.Workspace{
		"ids recorded":   {ID: "ws-1", Repository: "acme/web", OwnerID: 1, OrganisationID: 2, RepositoryID: 3},
		"ids unrecorded": {ID: "ws-2", Repository: "acme/web", TokenRefusal: workspace.TokenIDsUnrecorded},
	} {
		if _, ready := c.startToken(t.Context(), ws, workspace.Compute{ID: "c-" + ws.ID}, below); ready {
			t.Errorf("%s: a start for a host below the token's wire is ready", name)
		}
	}

	if access.mints != 0 {
		t.Errorf("%d mints for starts a host below the token's wire cannot take", access.mints)
	}
}

// stallingAccess holds its first stalls revocations until their bound, and answers the
// rest at once, recording each it answered.
type stallingAccess struct {
	revokingAccess

	stalls int
	asked  int
}

func (s *stallingAccess) Revoke(ctx context.Context, tok github.RepositoryToken) error {
	s.mu.Lock()
	s.asked++
	stall := s.asked <= s.stalls
	s.mu.Unlock()

	if stall {
		<-ctx.Done()

		return ctx.Err()
	}

	return s.revokingAccess.Revoke(ctx, tok)
}

// A STOPPING CONTROLLER'S DRAIN SHARES ITS BOUND ACROSS EVERY WAVE OF THE QUEUE: two waves
// that stall to their bound leave the third its requests, where a bound of ten seconds
// each would spend the whole fifteen on the first two.
func TestADrainLeavesEveryWaveARequest(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
		access := &stallingAccess{stalls: 2 * tokenDrainWorkers}
		c := &Controller{Requests: &Requests{access: access}, log: slog.New(slog.DiscardHandler),
			now: func() time.Time { return now }, tokens: map[string]*computeTokens{}}

		for i := range 3 * tokenDrainWorkers {
			c.queueRevocation(github.NewRepositoryToken(fmt.Sprintf("ghs_%d", i), now.Add(time.Hour), 7777,
				"acme/web"), now)
		}

		c.drainRevocations(t.Context())

		if len(access.revoked) != tokenDrainWorkers {
			t.Errorf("the drain confirmed %d revocations after two stalled waves, want the third wave's %d",
				len(access.revoked), tokenDrainWorkers)
		}
	})
}

// NO TOKEN THE CONTROLLER HOLDS IS RENDERED BY FMT OR SLOG: each type that holds one, and
// the Controller that holds them all, renders without its bearer, which fmt would
// otherwise reach through an unexported field past the token's own redaction. A
// Controller, like a compute's tokens, is only ever held by pointer (New answers one),
// and renders on the pointer as its other methods are.
func TestTheTokensBookkeepingRendersNoBearer(t *testing.T) {
	t.Parallel()

	const bearer = "ghs_sentinel-bearer-0123456789"

	tok := github.NewRepositoryToken(bearer, time.Now().Add(time.Hour), 7777, "acme/web")
	st := &computeTokens{live: []liveToken{{tok: tok, delivered: true}}}
	pending := pendingRevocation{tok: tok}
	c := &Controller{tokens: map[string]*computeTokens{"c1": st}, revoking: []pendingRevocation{pending}}

	for name, value := range map[string]any{
		"a live token":         st.live[0],
		"a compute's tokens":   st,
		"a pending revocation": pending,
		"the revocation queue": c.revoking,
		"the controller":       c,
	} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
			if got := fmt.Sprintf(verb, value); strings.Contains(got, bearer) || strings.Contains(got,
				fmt.Sprintf("%x", bearer)) {
				t.Errorf("%s rendered with %s holds the bearer: %s", name, verb, got)
			}
		}

		var out strings.Builder

		slog.New(slog.NewJSONHandler(&out, nil)).Info("rendered", "value", value)
		slog.New(slog.NewTextHandler(&out, nil)).Info("rendered", "value", value)

		if strings.Contains(out.String(), bearer) {
			t.Errorf("%s logged holds the bearer: %s", name, out.String())
		}
	}
}

// THE REFUSAL REASONS ARE A CLOSED SET THE TOKENS' CODE NAMES, so a reason it records is
// one the ledger keeps.
func TestEveryRefusalTheTokensRecordIsOneTheLedgerKeeps(t *testing.T) {
	t.Parallel()

	for _, why := range []workspace.TokenRefusal{
		refusalOf(github.ErrNoWriteAccess), refusalOf(github.ErrNotCovered), refusalOf(github.ErrOutsideTarget),
		workspace.TokenIDsUnrecorded,
	} {
		if !why.Valid() || why.Describe() == "" {
			t.Errorf("%q is recorded by the tokens' code and is not a reason the ledger keeps", why)
		}
	}
}

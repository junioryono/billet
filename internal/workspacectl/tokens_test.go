package workspacectl

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/github"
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
		now: func() time.Time { return now }, tokens: map[string]*computeTokens{}}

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

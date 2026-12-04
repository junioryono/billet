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
	"github.com/junioryono/billet/internal/config"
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

	// WITH NONE KNOWN DELIVERED, as after a restart, never past five minutes: the guest may
	// hold a token another process delivered, with as little as its renewal point left.
	for failures, want := range map[int]time.Duration{
		1: 30 * time.Second, 2: time.Minute, 3: 2 * time.Minute, 4: 4 * time.Minute, 5: 5 * time.Minute,
		9: 5 * time.Minute,
	} {
		if got := (&computeTokens{failures: failures}).wait(now); got != want {
			t.Errorf("with no token known in the guest, failure %d waits %s, want %s", failures, got, want)
		}
	}

	// THE DOUBLING ITSELF STILL REACHES THE RENEWAL'S LENGTH, where nothing caps it.
	if got := backoff(9); got != 20*time.Minute {
		t.Errorf("the ninth failure's back-off is %s, want 20m", got)
	}

	// TWENTY MINUTES LEFT, AT ITS RENEWAL POINT: no wait past five.
	held := &computeTokens{failures: 9, live: []liveToken{{
		tok:       github.NewRepositoryToken("ghs_held", now.Add(20*time.Minute), 7777, "acme/web"),
		delivered: true,
	}}}

	if got := held.wait(now); got != 5*time.Minute {
		t.Errorf("with twenty minutes left on the guest's token, a ninth failure waits %s, want 5m", got)
	}

	// AND NEVER PAST WHAT IS LEFT, however little: a quarter of a minute is fifteen seconds.
	held.live[0].tok = github.NewRepositoryToken("ghs_held", now.Add(time.Minute), 7777, "acme/web")

	if got := held.wait(now); got != 15*time.Second {
		t.Errorf("with a minute left, a failure waits %s, want 15s", got)
	}

	// A GUEST'S TOKEN ALREADY EXPIRED is as good as none known.
	held.live[0].tok = github.NewRepositoryToken("ghs_held", now.Add(-time.Minute), 7777, "acme/web")

	if got := held.wait(now); got != tokenUnknownCap {
		t.Errorf("with the guest's token expired, a ninth failure waits %s, want %s", got, tokenUnknownCap)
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
	target := nodeplane.WorkspaceTarget{Wire: nodeapi.VersionTokenReceiver}

	c.startMints = tokenStartBudget

	if deliveries, ready := c.startToken(t.Context(), ws, cmp, target); ready || len(deliveries) != 0 ||
		access.mints != 0 {
		t.Errorf("a start past the pass's allowance = %d deliveries, ready %t, %d mints; want it to wait unasked",
			len(deliveries), ready, access.mints)
	}

	// LESS THAN THE MINIMUM LEFT IS AS GOOD AS NONE: a mint cut short by the pass would read
	// as GitHub's failure.
	c.startMints = tokenStartBudget - tokenStartMinimum + time.Second

	if _, ready := c.startToken(t.Context(), ws, cmp, target); ready || access.mints != 0 {
		t.Errorf("a start with less than the minimum left = ready %t, %d mints; want it to wait unasked", ready,
			access.mints)
	}

	c.startMints = tokenStartBudget - tokenStartMinimum

	if _, ready := c.startToken(t.Context(), ws, cmp, target); ready || access.mints != 1 {
		t.Errorf("a start within the allowance = ready %t, %d mints; want it asked, and waiting on the answer",
			ready, access.mints)
	}
}

// stallingMints holds every mint until its context ends, counting them.
type stallingMints struct {
	revokingAccess

	mints int
}

func (s *stallingMints) Mint(ctx context.Context, _ workspace.Workspace) (github.RepositoryToken, error) {
	s.mu.Lock()
	s.mints++
	s.mu.Unlock()

	<-ctx.Done()

	return github.RepositoryToken{}, ctx.Err()
}

// A PASS'S START ALLOWANCE IS SPENT BY THE MINTS IT WAITS ON, AND A MINT BEGUN NEAR ITS END
// IS BOUNDED BY WHAT IS LEFT: two starts whose mints stall use the two minutes, ninety
// seconds and then thirty, and a third waits for the next pass, which asks it.
func TestAPassesStartAllowanceIsSpentByTheMintsItWaitsOn(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
		access := &stallingMints{}
		c := &Controller{Requests: &Requests{access: access}, log: slog.New(slog.DiscardHandler),
			now: func() time.Time { return now }, tokens: map[string]*computeTokens{}}

		target := nodeplane.WorkspaceTarget{Wire: nodeapi.VersionTokenReceiver}
		start := func(i int) {
			ws := workspace.Workspace{ID: fmt.Sprintf("ws-%d", i), Repository: "acme/web", OwnerID: 1,
				OrganisationID: 2, RepositoryID: 3}

			if _, ready := c.startToken(t.Context(), ws, workspace.Compute{ID: fmt.Sprintf("c-%d", i)},
				target); ready {
				t.Errorf("start %d, its mint stalled, is ready", i)
			}
		}

		began := time.Now()

		for i := range 3 {
			start(i)
		}

		if access.mints != 2 || time.Since(began) != tokenStartBudget {
			t.Errorf("three starts asked %d mints in %s, want two in the pass's %s", access.mints,
				time.Since(began), tokenStartBudget)
		}

		// THE NEXT PASS BEGINS WITH THE WHOLE ALLOWANCE, and the start that waited is asked.
		c.startMints = 0
		start(2)

		if access.mints != 3 {
			t.Errorf("the next pass asked %d mints in all, want the waiting start's", access.mints)
		}
	})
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

	below := nodeplane.WorkspaceTarget{Wire: nodeapi.VersionTokenReceiver - 1}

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

	// AN ATTEMPT ON A CONTEXT ALREADY ENDED NEVER REACHED GITHUB: it is not counted.
	if err := ctx.Err(); err != nil {
		return err
	}

	return s.revokingAccess.Revoke(ctx, tok)
}

// A STOPPING CONTROLLER'S DRAIN SHARES ITS BOUND ACROSS EVERY WAVE OF THE QUEUE, down to a
// second each: waves that stall to their bound leave the last its live requests, where a
// bound of ten seconds each would spend the whole fifteen on the first two. (Below a
// second a healthy GitHub's round trip would fail every attempt, so a queue of more than
// sixty that all stall leaves its tail unasked.)
func TestADrainLeavesEveryWaveARequest(t *testing.T) {
	t.Parallel()

	for _, waves := range []int{3, 8} {
		t.Run(fmt.Sprintf("%d waves", waves), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
				access := &stallingAccess{stalls: (waves - 1) * tokenDrainWorkers}
				c := &Controller{Requests: &Requests{access: access}, log: slog.New(slog.DiscardHandler),
					now: func() time.Time { return now }, tokens: map[string]*computeTokens{}}

				for i := range waves * tokenDrainWorkers {
					c.queueRevocation(github.NewRepositoryToken(fmt.Sprintf("ghs_%d", i), now.Add(time.Hour), 7777,
						"acme/web"), now)
				}

				c.drainRevocations(t.Context())

				if len(access.revoked) != tokenDrainWorkers {
					t.Errorf("the drain confirmed %d revocations after %d stalled waves, want the last wave's %d",
						len(access.revoked), waves-1, tokenDrainWorkers)
				}
			})
		})
	}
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

// A NODE'S WORDS ARE SCRUBBED OF EVERY VALUE WHOLE, values that hold or overlap one
// another among them, and of every occurrence (#1008).
func TestEveryValueIsScrubbedWhole(t *testing.T) {
	t.Parallel()

	for text, want := range map[string]string{
		"aaaaBBBBcccc":            "[redacted]",
		"x aaaaBBBB y BBBBcccc z": "x [redacted] y [redacted] z",
		"aaaaBBBBaaaaBBBB":        "[redacted]",
		"nothing here":            "nothing here",
	} {
		if got := redactAll(text, []string{"aaaaBBBB", "BBBBcccc"}); got != want {
			t.Errorf("%q scrubbed to %q, want %q", text, got, want)
		}
	}
}

// A NODE'S WORDS ARE SCRUBBED OF A CEPHFS HOME'S KEY (#1157): a node that echoed the key it
// was handed would otherwise put one that still works into the log and the ledger.
func TestANodesWordsAreScrubbedOfACephFSKey(t *testing.T) {
	t.Parallel()

	const key = "AQBzZWNyZXR0aRAAMDEyMzQ1Njc4OWFiY2RlZg=="

	deliveries := nodeapi.WorkspaceDeliveries{{Kind: nodeapi.DeliveryHome, Home: &nodeapi.HomeDelivery{
		Backend: config.HomesCephFS, Owner: nodeapi.HomeOwner{Org: 42, User: 7},
		Ceph: &nodeapi.CephHomeDelivery{Key: nodeapi.NewCredential(key)}}}}

	if got := scrubbed("the mount refused "+key+" twice: "+key, deliveries); strings.Contains(got, key) ||
		got != "the mount refused [redacted] twice: [redacted]" {
		t.Errorf("a node's words scrubbed to %q", got)
	}

	// A VALUE ANOTHER DELIVERY CARRIES INSIDE THE KEY, before it: redacted one delivery at a
	// time, the secret would break the key up and leave its tail in the text.
	secret := key[4:20]
	overlapping := append(nodeapi.WorkspaceDeliveries{{Kind: nodeapi.DeliveryWorkspaceSecrets,
		Secrets: &nodeapi.SecretSet{Epoch: 1, Sequence: 1, Entries: []nodeapi.SecretEntry{
			{Target: "env", Name: "PART", Value: nodeapi.NewSecretBytes([]byte(secret))}}}}}, deliveries...)

	if got := scrubbed("the mount refused "+key, overlapping); got != "the mount refused [redacted]" {
		t.Errorf("a node's words naming a key that holds a secret scrubbed to %q", got)
	}
}

// A HOME IS RENEWED UNDER A REMOVAL ITS OWNER ASKED WITHOUT DISCARD, which may leave the
// workspace running, as its repository tokens are; a suspend or a destroy stops it.
func TestAGuardedRemovalKeepsAHomeRenewed(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		ws   workspace.Workspace
		want bool
	}{
		"nothing asked":     {workspace.Workspace{}, false},
		"a suspend":         {workspace.Workspace{Request: workspace.RequestSuspend}, true},
		"a destroy":         {workspace.Workspace{Request: workspace.RequestDestroy}, true},
		"a guarded removal": {workspace.Workspace{Request: workspace.RequestDestroy, RequestGuarded: true}, false},
	} {
		if got := aboutToStop(tc.ws); got != tc.want {
			t.Errorf("%s: aboutToStop = %v, want %v", name, got, tc.want)
		}
	}
}

// A START ASKED AGAIN FOR A VMM ITS NODE SAID HOLDS NO TOKEN IS STILL ASKED A MINT (#1191):
// the mint is what proves its owner, and its secrets ride that proof; a start that went ahead
// without one would carry the empty set to a guest whose owner nobody refused.
func TestAStartAskedAgainForAGuestHoldingNoTokenIsStillMinted(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	access := &mintingAccess{}
	c := &Controller{Requests: &Requests{access: access}, log: slog.New(slog.DiscardHandler),
		now: func() time.Time { return now }, tokens: map[string]*computeTokens{}}

	ws := workspace.Workspace{ID: "ws-1", Repository: "acme/web", OwnerID: 1, OrganisationID: 2, RepositoryID: 3}
	cmp := workspace.Compute{ID: "c1", WorkspaceID: ws.ID}
	c.tokensOf(cmp.ID).tokenUnsupported = true

	// GITHUB DOES NOT ANSWER THE MINT: the start waits, never goes ahead unproved.
	if deliveries, ready := c.startToken(t.Context(), ws, cmp,
		nodeplane.WorkspaceTarget{Wire: nodeapi.VersionTokenReceiver}); ready || len(deliveries) != 0 ||
		access.mints != 1 {
		t.Errorf("a start asked again for a guest holding no token = %d deliveries, ready %t, %d mints; want one "+
			"mint asked, and the start waiting on it", len(deliveries), ready, access.mints)
	}
}

// A CAPTURE'S COMPONENTS ARE RECORDED AS THIS BILLET KNOWS THEM (#1230): a node that named none
// records none, and so does one naming any name this build does not know, never the list read
// past it and never refusing the golden's record.
func TestACapturesComponentsAreThoseThisBilletKnows(t *testing.T) {
	t.Parallel()

	if got := knownComponents(nil); got != nil {
		t.Errorf("a capture that named none recorded %v", got)
	}

	named := []string{"codex", "claude-code"}
	if got := knownComponents(&named); got == nil ||
		!slices.Equal(*got, []config.ImageComponent{config.ComponentCodex, config.ComponentClaudeCode}) {
		t.Errorf("a capture naming %v recorded %v", named, got)
	}

	// ONE NAME THIS BILLET DOES NOT KNOW: none recorded, never the list read past it.
	unknown := []string{"codex", "gemini", "claude-code"}
	if got := knownComponents(&unknown); got != nil {
		t.Errorf("a capture naming %v recorded %v, want none", unknown, *got)
	}

	empty := []string{}
	if got := knownComponents(&empty); got == nil || len(*got) != 0 {
		t.Errorf("a capture naming nothing recorded %v, want an empty list, not none", got)
	}
}

// refusingMints answers every mint with GitHub's refusal of the owner.
type refusingMints struct{ revokingAccess }

func (*refusingMints) Mint(context.Context, workspace.Workspace) (github.RepositoryToken, error) {
	return github.RepositoryToken{}, fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess)
}

// A REFUSAL A MINT LEARNS OWES ITS REMOVAL FROM THEN ON (#1380): a start's mint refused while
// no renewal reaches its compute records the debt itself, so a later answer GitHub does not
// give, which clears the refusal, leaves the removal owed.
func TestARefusalAMintLearnsOwesItsRemoval(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	c := &Controller{Requests: &Requests{access: &refusingMints{}}, log: slog.New(slog.DiscardHandler),
		now: func() time.Time { return now }, tokens: map[string]*computeTokens{}}

	// THE LEDGER ALREADY SAYS SO, so recording it writes nothing.
	ws := workspace.Workspace{ID: "ws-1", Repository: "acme/web", OwnerID: 1, OrganisationID: 2, RepositoryID: 3,
		TokenRefusal: workspace.TokenNoWriteAccess}
	cmp := workspace.Compute{ID: "c1", WorkspaceID: ws.ID}
	st := c.tokensOf(cmp.ID)

	// AN EARLIER PROOF THE REFUSAL ENDS: its cadence must not hold the next proof back.
	st.provedAt = now.Add(-time.Minute)

	if _, outcome := c.mint(t.Context(), ws, cmp, st); outcome != mintRefused {
		t.Fatalf("a refused mint answered %v, want refused", outcome)
	}

	if !st.refused || !st.withdrawOwed || st.owedFromLedger {
		t.Errorf("a refused mint left refused %t, withdrawOwed %t, owedFromLedger %t; want the removal owed on "+
			"this process's own word", st.refused, st.withdrawOwed, st.owedFromLedger)
	}

	if !st.provedAt.IsZero() {
		t.Errorf("a refused mint left the earlier proof's time %s standing", st.provedAt)
	}
}

// A GUEST THAT HOLDS NO TOKEN KEEPS THE MINT'S OWN PROOF TIME (#1380): its owner was proved
// when the token was minted, which the mint recorded, so a token minted at the node's answer's
// very moment is no reason to prove the owner again at once.
func TestAGuestThatHoldsNoTokenKeepsItsMintsProofTime(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	c := &Controller{Requests: &Requests{access: &revokingAccess{}}, log: slog.New(slog.DiscardHandler),
		now: func() time.Time { return now }, tokens: map[string]*computeTokens{}}

	ws := workspace.Workspace{ID: "ws-1", Repository: "acme/web", OwnerID: 1, OrganisationID: 2, RepositoryID: 3}
	cmp := workspace.Compute{ID: "c1", WorkspaceID: ws.ID}
	st := c.tokensOf(cmp.ID)
	st.provedAt = now
	st.live = []liveToken{{tok: github.NewRepositoryToken("ghs_minted", now.Add(time.Hour), 3, "acme/web")}}

	c.tokenUnheld(t.Context(), ws, cmp, st)

	if !st.provedAt.Equal(now) || !st.tokenUnsupported {
		t.Errorf("a guest that holds no token left proof time %s (unsupported %t), want the mint's %s",
			st.provedAt, st.tokenUnsupported, now)
	}
}

package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// tokenClock is a clock a test moves, which the controller and the minted tokens'
// expiries both read.
type tokenClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *tokenClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

func (c *tokenClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.t = c.t.Add(d)
}

// tokenAccess grants as grantedAccess does, mints numbered tokens lasting an hour on
// clock, answers err in place of a mint while it is set, and records every attempt and
// every revocation.
type tokenAccess struct {
	grantedAccess

	clock *tokenClock

	mu       sync.Mutex
	err      error
	attempts int
	minted   int
	// proofs counts the proofs of an owner asked without a token, and provedRepository
	// and provedOwner are what the latest asked.
	proofs           int
	provedRepository string
	provedOwner      alloc.ProvedOwner
	// revoked is every revocation asked, confirmed or not, and revokeErr what each
	// answers while it is set.
	revoked   []string
	revokeErr error
	// onMint runs as each mint is asked, before it answers, outside the lock.
	onMint func()
}

func (a *tokenAccess) Mint(_ context.Context, ws workspace.Workspace) (github.RepositoryToken, error) {
	a.mu.Lock()
	hook := a.onMint
	a.mu.Unlock()

	if hook != nil {
		hook()
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	a.attempts++

	if a.err != nil {
		return github.RepositoryToken{}, a.err
	}

	a.minted++

	return github.NewRepositoryToken(fmt.Sprintf("ghs_minted-%d", a.minted), a.clock.now().Add(time.Hour),
		ws.RepositoryID, ws.Repository), nil
}

func (a *tokenAccess) Revoke(_ context.Context, tok github.RepositoryToken) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.revoked = append(a.revoked, tok.Bearer())

	return a.revokeErr
}

// ProveOwner answers as a mint's proof does, err or nothing: a node below the token's
// receiver's wire is proved without a token (#1191).
func (a *tokenAccess) ProveOwner(_ context.Context, repository string, owner alloc.ProvedOwner) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.proofs++
	a.provedRepository, a.provedOwner = repository, owner

	return a.err
}

// proved is how many proofs without a token were asked, and what the latest asked.
func (a *tokenAccess) proved() (int, string, alloc.ProvedOwner) {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.proofs, a.provedRepository, a.provedOwner
}

func (a *tokenAccess) setRevokeErr(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.revokeErr = err
}

func (a *tokenAccess) setOnMint(hook func()) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.onMint = hook
}

func (a *tokenAccess) set(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.err = err
}

func (a *tokenAccess) counts() (attempts, minted int, revoked []string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.attempts, a.minted, slices.Clone(a.revoked)
}

// tokensSent is the token each command of kind carried, in order, "" for one that
// carried none.
func (w *scriptedWire) tokensSent(kind nodeapi.CommandKind) []string {
	w.mu.Lock()
	defer w.mu.Unlock()

	var out []string

	for idx := range w.asked {
		c := &w.asked[idx]
		if c.Kind != kind {
			continue
		}

		token := ""
		for _, d := range c.Workspace.Deliveries {
			if d.Kind == nodeapi.DeliveryRepositoryToken {
				token = d.Token.Reveal()
			}
		}

		out = append(out, token)
	}

	return out
}

// deliveriesSent is every delivery each command of kind carried, in order.
func (w *scriptedWire) deliveriesSent(kind nodeapi.CommandKind) []nodeapi.WorkspaceDelivery {
	w.mu.Lock()
	defer w.mu.Unlock()

	var out []nodeapi.WorkspaceDelivery

	for idx := range w.asked {
		if c := &w.asked[idx]; c.Kind == kind {
			out = append(out, c.Workspace.Deliveries...)
		}
	}

	return out
}

// tokenController is a controller over a fresh ledger whose owners GitHub grants, on a
// clock the test moves.
func tokenController(t *testing.T) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire, *tokenAccess,
	*tokenClock,
) {
	t.Helper()

	clock := &tokenClock{t: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	access := &tokenAccess{clock: clock}
	ctl, a, wire := controllerOver(t, workspacectl.WithWriteAccess(access), workspacectl.WithClock(clock.now))

	return ctl, a, wire, access, clock
}

// passes runs n passes, logging what each reported.
func passes(t *testing.T, ctl *workspacectl.Controller, n int) {
	t.Helper()

	for range n {
		if err := ctl.Pass(t.Context()); err != nil {
			t.Logf("a pass reported: %v", err)
		}
	}
}

// tokenRefusalOf is why the ledger says ws has no token.
func tokenRefusalOf(t *testing.T, a *alloc.Allocator, id string) workspace.TokenRefusal {
	t.Helper()

	ws, err := a.Workspace(t.Context(), id)
	if err != nil {
		t.Fatalf("read workspace %s: %v", id, err)
	}

	return ws.TokenRefusal
}

// A WORKSPACE STARTS WITH ITS TOKEN, AND IS GIVEN THE NEXT BEFORE THE LAST REACHES ITS
// RENEWAL POINT (#1001): the launch carries the token minted for it, nothing is
// delivered while it is good, a renewal mints, proving the owner again, and delivers the
// next only to a process at the token's wire, and the token it replaces is not revoked.
func TestAStartCarriesItsTokenAndARenewalReplacesIt(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := tokenController(t)
	ws := runningWorkspace(t, ctl, a)

	if got := wire.tokensSent(nodeapi.CommandWorkspaceLaunch); !slices.Equal(got, []string{"ghs_minted-1"}) {
		t.Fatalf("the launches carried %q, want the first token", got)
	}

	passes(t, ctl, 2)

	if n := wire.count(nodeapi.CommandWorkspaceDeliver); n != 0 {
		t.Fatalf("a token good for most of its hour was delivered again %d times", n)
	}

	clock.advance(time.Hour - github.RepositoryTokenRenewal - time.Second)
	passes(t, ctl, 1)

	if _, minted, _ := access.counts(); minted != 1 {
		t.Fatalf("a token a second before its renewal point was renewed: %d minted", minted)
	}

	clock.advance(2 * time.Second)
	passes(t, ctl, 2)

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); !slices.Equal(got, []string{"ghs_minted-2"}) {
		t.Fatalf("the renewals delivered %q, want the second token once", got)
	}

	wire.mu.Lock()
	floor := wire.floors[nodeapi.CommandWorkspaceDeliver]
	wire.mu.Unlock()

	// AT THE TOKEN'S RECEIVER'S WIRE (#1191): a process below it would merge the token into
	// its guest's metadata.
	if floor != nodeapi.VersionTokenReceiver {
		t.Errorf("the deliver was dispatched at floor %d, want %d", floor, nodeapi.VersionTokenReceiver)
	}

	if _, _, revoked := access.counts(); len(revoked) != 0 {
		t.Errorf("a renewal revoked %q, which the owner was just proved able to hold", revoked)
	}

	if why := tokenRefusalOf(t, a, ws.ID); why != "" {
		t.Errorf("a workspace with its token says it has none: %q", why)
	}
}

// A START WHOSE ANSWER WAS LOST IS ASKED AGAIN WITH THE SAME TOKEN: one minted for its
// compute and before its renewal point may already be in the guest, and a mint per
// attempt would leave tokens live that nothing delivered.
func TestAStartWhoseAnswerWasLostReusesItsToken(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, _ := tokenController(t)

	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	g := publishedGoldenThrough(t, ctl, a)

	ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "lost", GoldenID: g.ID, By: "test"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 3)

	wire.mu.Lock()
	wire.loseLaunch = false
	wire.mu.Unlock()

	passes(t, ctl, 2)

	if got := wire.tokensSent(nodeapi.CommandWorkspaceLaunch); len(got) < 2 ||
		slices.ContainsFunc(got, func(tok string) bool { return tok != "ghs_minted-1" }) {
		t.Errorf("the launches carried %q, want the one token every time", got)
	}

	if _, minted, _ := access.counts(); minted != 1 {
		t.Errorf("%d tokens were minted for one start", minted)
	}

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateRunning {
		t.Errorf("the workspace is %s, %v", got.State, err)
	}
}

// AN OWNER GITHUB REFUSES GETS NO FURTHER TOKEN, AND THE ONE IN THE GUEST IS REVOKED
// (#1001): the workspace runs on without one, says why, and is proved again only after a
// wait; an owner proved again later is given one, and the refusal is cleared.
func TestAnOwnerGitHubRefusesLosesTheTokenAndRunsOn(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := tokenController(t)
	ws := runningWorkspace(t, ctl, a)

	access.set(fmt.Errorf("github: proved %s: %w", ws.Repository, github.ErrNoWriteAccess))
	clock.advance(time.Hour - github.RepositoryTokenRenewal)
	passes(t, ctl, 1)

	attempts, _, revoked := access.counts()
	if !slices.Equal(revoked, []string{"ghs_minted-1"}) {
		t.Fatalf("the refusal revoked %q, want the token in the guest", revoked)
	}

	if why := tokenRefusalOf(t, a, ws.ID); why != workspace.TokenNoWriteAccess {
		t.Errorf("the workspace says %q, want that its owner may not write", why)
	}

	if n := wire.count(nodeapi.CommandWorkspaceDeliver); n != 0 {
		t.Errorf("a refused owner was delivered %d tokens", n)
	}

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateRunning {
		t.Errorf("the refused owner's workspace is %s, %v; it runs on", got.State, err)
	}

	clock.advance(time.Minute)
	passes(t, ctl, 2)

	if again, _, _ := access.counts(); again != attempts {
		t.Errorf("a refused owner was proved again %d times within its wait", again-attempts)
	}

	access.set(nil)
	clock.advance(github.RepositoryTokenRenewal)
	passes(t, ctl, 1)

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); !slices.Equal(got, []string{"ghs_minted-2"}) {
		t.Errorf("an owner proved again was delivered %q", got)
	}

	if why := tokenRefusalOf(t, a, ws.ID); why != "" {
		t.Errorf("an owner given a token again still reads as refused: %q", why)
	}
}

// A START WHOSE OWNER GITHUB REFUSES GOES AHEAD WITHOUT A TOKEN, AND SAYS SO; ONE GITHUB
// CANNOT ANSWER ABOUT WAITS FOR ITS TOKEN, AND STARTS WITH IT ONCE ASKED AGAIN.
func TestAStartIsGivenItsTokenOrWaitsOrSaysWhyNot(t *testing.T) {
	t.Parallel()

	t.Run("refused", func(t *testing.T) {
		t.Parallel()

		ctl, a, wire, access, _ := tokenController(t)
		access.set(github.ErrNotCovered)

		ws := runningWorkspace(t, ctl, a)

		if got := wire.tokensSent(nodeapi.CommandWorkspaceLaunch); !slices.Equal(got, []string{""}) {
			t.Errorf("a refused owner's launch carried %q, want no token", got)
		}

		if why := tokenRefusalOf(t, a, ws.ID); why != workspace.TokenNotCovered {
			t.Errorf("the workspace says %q, want the installation does not reach it", why)
		}
	})

	t.Run("could not tell", func(t *testing.T) {
		t.Parallel()

		ctl, a, wire, access, clock := tokenController(t)
		access.set(errors.New("github: GitHub did not answer in full"))

		g := publishedGoldenThrough(t, ctl, a)

		ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
			Repository: "acme/web", Name: "waiting", GoldenID: g.ID, By: "test"})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		passes(t, ctl, 3)

		if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
			t.Fatalf("a start GitHub could not answer about was sent %d times", n)
		}

		access.set(nil)
		clock.advance(time.Minute)
		passes(t, ctl, 2)

		if got := wire.tokensSent(nodeapi.CommandWorkspaceLaunch); !slices.Equal(got, []string{"ghs_minted-1"}) {
			t.Errorf("the start asked again carried %q", got)
		}

		if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateRunning ||
			got.TokenRefusal != "" {
			t.Errorf("the workspace is %s (%q), %v", got.State, got.TokenRefusal, err)
		}
	})

	t.Run("below the token's wire", func(t *testing.T) {
		t.Parallel()

		ctl, a, wire, access, _ := tokenController(t)

		wire.mu.Lock()
		wire.wires = map[string]int{ctlNode: nodeapi.VersionRepositoryToken - 1}
		wire.mu.Unlock()

		g := publishedGoldenThrough(t, ctl, a)

		if _, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
			Repository: "acme/web", Name: "older", GoldenID: g.ID, By: "test"}); err != nil {
			t.Fatalf("Create: %v", err)
		}

		passes(t, ctl, 3)

		if attempts, _, _ := access.counts(); attempts != 0 || wire.count(nodeapi.CommandWorkspaceLaunch) != 0 {
			t.Errorf("a host below the token's wire was minted %d tokens and sent %d launches", attempts,
				wire.count(nodeapi.CommandWorkspaceLaunch))
		}

		// THE CONTROL: the same start, its host at the token's wire, goes, so what held it
		// above was the wire and nothing else.
		wire.mu.Lock()
		wire.wires = nil
		wire.mu.Unlock()

		passes(t, ctl, 1)

		if got := wire.tokensSent(nodeapi.CommandWorkspaceLaunch); !slices.Equal(got, []string{"ghs_minted-1"}) {
			t.Errorf("the start, its host at the token's wire, carried %q", got)
		}
	})
}

// A GRANT OTHER THAN THE ONE ASKED IS THE INSTALLATION'S, NOT A PASSING FAULT: the token
// in the guest is kept and the mint backs off for the renewal's length, but never past a
// quarter of what the guest's token has left (five of its twenty minutes at the renewal
// point), where a fault GitHub could not answer through is asked again after thirty
// seconds.
func TestAScopeMismatchBacksOffAndAPassingFaultDoesNot(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		err   error
		after time.Duration
	}{
		{"a scope mismatch", fmt.Errorf("%w: refused", github.ErrScopeMismatch), github.RepositoryTokenRenewal / 4},
		{"a passing fault", errors.New("github: GitHub did not answer in full"), 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctl, a, _, access, clock := tokenController(t)
			ws := runningWorkspace(t, ctl, a)

			access.set(tc.err)
			clock.advance(time.Hour - github.RepositoryTokenRenewal)
			passes(t, ctl, 1)

			first, _, revoked := access.counts()
			if len(revoked) != 0 || tokenRefusalOf(t, a, ws.ID) != "" {
				t.Fatalf("%s revoked %q and says %q: the owner was just proved", tc.name, revoked,
					tokenRefusalOf(t, a, ws.ID))
			}

			clock.advance(tc.after - time.Second)
			passes(t, ctl, 1)

			if attempts, _, _ := access.counts(); attempts != first {
				t.Errorf("%s was asked again %d times before its wait", tc.name, attempts-first)
			}

			clock.advance(2 * time.Second)
			passes(t, ctl, 1)

			if attempts, _, _ := access.counts(); attempts != first+1 {
				t.Errorf("%s was asked again %d times after its wait, want once", tc.name, attempts-first)
			}
		})
	}
}

// A TOKEN WHOSE DELIVERY WAS NOT PROVED IS DELIVERED AGAIN, NOT MINTED AGAIN, while it is
// before its renewal point: it may already be in the guest.
func TestADeliverWhoseAnswerWasLostIsDeliveredAgainWithoutAMint(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := tokenController(t)
	runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.deliverFails = true
	wire.mu.Unlock()

	clock.advance(time.Hour - github.RepositoryTokenRenewal)
	passes(t, ctl, 1)
	clock.advance(time.Minute)
	passes(t, ctl, 1)

	wire.mu.Lock()
	wire.deliverFails = false
	wire.mu.Unlock()

	clock.advance(time.Minute)
	passes(t, ctl, 2)

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); !slices.Equal(got,
		[]string{"ghs_minted-2", "ghs_minted-2", "ghs_minted-2"}) {
		t.Errorf("the deliveries carried %q, want the one renewed token until one was proved", got)
	}

	if _, minted, revoked := access.counts(); minted != 2 || len(revoked) != 0 {
		t.Errorf("%d tokens minted and %q revoked, want 2 and none", minted, revoked)
	}
}

// A COMPUTE THAT ENDS HAS EVERY TOKEN IT WAS GIVEN REVOKED: its VMM is gone, and a token
// its guest copied out must not outlive it.
func TestAComputeThatEndsHasItsTokensRevoked(t *testing.T) {
	t.Parallel()

	ctl, a, _, access, _ := tokenController(t)
	ws := runningWorkspace(t, ctl, a)

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("Request destroy: %v", err)
	}

	passes(t, ctl, 4)

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateDestroyed {
		t.Fatalf("the workspace is %s, %v, want destroyed", got.State, err)
	}

	if _, _, revoked := access.counts(); !slices.Equal(revoked, []string{"ghs_minted-1"}) {
		t.Errorf("a destroyed workspace's tokens revoked: %q, want its one", revoked)
	}
}

// A CONTROLLER THAT STARTS KNOWS NO TOKEN, SO IT MINTS EVERY RUNNING WORKSPACE A FRESH
// ONE: the ledger keeps nobody's token, and the one an earlier process delivered may be
// near its end.
func TestANewControllerMintsEveryRunningWorkspaceAFreshToken(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := tokenController(t)
	runningWorkspace(t, ctl, a)

	next, err := workspacectl.New(a, wire, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, ctlDeployment, nil,
		workspacectl.WithWriteAccess(access), workspacectl.WithClock(clock.now))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	passes(t, next, 2)

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); !slices.Equal(got, []string{"ghs_minted-2"}) {
		t.Errorf("the new controller delivered %q, want a fresh token once", got)
	}
}

// publishedGoldenThrough publishes a golden of acme/web as runningWorkspace does, and
// fingerprints the host, without creating a workspace.
func publishedGoldenThrough(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator) workspace.Golden {
	t.Helper()

	return publishedGoldenOf(t, ctl, a, "acme/web", 7777)
}

// publishedGoldenOf publishes a golden of repository, GitHub's repository id, and
// fingerprints the host.
func publishedGoldenOf(t *testing.T, ctl *workspacectl.Controller, a *alloc.Allocator, repository string,
	id int64,
) workspace.Golden {
	t.Helper()

	ctx := t.Context()

	g, b, err := a.RequestGoldenBuild(ctx, alloc.GoldenBuildRequest{
		Scope: repository, RepositoryID: id, Image: "img", VCPU: 2, Memory: 4 * config.GiB, RequestedBy: "test",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	epoch, err := a.MarkComputeLaunching(ctx, b.ID, b.Epoch, "inc-1")
	if err != nil {
		t.Fatalf("MarkComputeLaunching: %v", err)
	}

	if epoch, err = a.MarkComputeRunning(ctx, b.ID, epoch); err != nil {
		t.Fatalf("MarkComputeRunning: %v", err)
	}

	if err := a.RecordGoldenEvidence(ctx, b.ID, epoch, "inc-1", ctlDeployment, workspace.GoldenEvidence{
		Deployment: ctlDeployment, Builder: b.ID, Scope: g.Scope, Disk: "golden-" + b.ID + "@g1",
		Fingerprint: "sha256:fp", Record: "sha256:r", State: "sha256:s", Memory: "sha256:m",
	}); err != nil {
		t.Fatalf("RecordGoldenEvidence: %v", err)
	}

	passes(t, ctl, 3)

	return g
}

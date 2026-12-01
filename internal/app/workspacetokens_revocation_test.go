package app

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// runUntilStopped runs ctl until cond holds, then stops it and waits for Run to return,
// so whatever a stopping controller does is done.
func runUntilStopped(t *testing.T, ctl *workspacectl.Controller, what string, cond func() bool) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		ctl.Run(ctx)
	}()

	deadline := time.Now().Add(30 * time.Second)

	for !cond() {
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("the controller never came to %s", what)
		}

		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	<-done
}

// EVERY TOKEN A STOPPING CONTROLLER NEVER PROVED DELIVERED IS REVOKED, EACH JUDGED ON ITS
// OWN: a start whose answer was lost past its token's renewal point holds two such
// tokens, and both go.
func TestAStoppingControllerRevokesEveryUndeliveredToken(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := tokenController(t)
	g := publishedGoldenThrough(t, ctl, a)

	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	if _, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "twice", GoldenID: g.ID, By: "test"}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 1)
	clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)

	runUntilStopped(t, ctl, "a second start", func() bool { return wire.count(nodeapi.CommandWorkspaceLaunch) >= 2 })

	_, minted, revoked := access.counts()
	if minted != 2 || !slices.Contains(revoked, "ghs_minted-1") || !slices.Contains(revoked, "ghs_minted-2") {
		t.Errorf("%d tokens minted, never delivered, and %q revoked at the stop, want both", minted, revoked)
	}
}

// EACH TOKEN IS JUDGED DELIVERED ON ITS OWN: a renewal whose delivery could not be told is
// revoked by a stopping controller, and the token before it, which the guest was proved
// to hold, is left to it.
func TestAStoppingControllerJudgesEachTokenOnItsOwn(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := tokenController(t)
	runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.deliverFails = true
	wire.mu.Unlock()

	clock.advance(time.Hour - github.RepositoryTokenRenewal)

	runUntilStopped(t, ctl, "the renewal's delivery", func() bool {
		return wire.count(nodeapi.CommandWorkspaceDeliver) >= 1
	})

	if _, _, revoked := access.counts(); slices.Contains(revoked, "ghs_minted-1") ||
		!slices.Contains(revoked, "ghs_minted-2") {
		t.Errorf("the stop revoked %q, want the renewal never proved delivered and not the token the guest holds",
			revoked)
	}
}

// A VMM MARKED STOPPING GIVES UP ITS TOKENS ON THE NEXT PASS, whatever its workspace
// still says: it never runs again.
func TestAComputeMarkedStoppingGivesUpItsTokens(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, _ := tokenController(t)
	ws := runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.stopUnproved = true
	wire.mu.Unlock()

	cmp, err := a.WorkspaceCompute(t.Context(), ws.CurrentCompute)
	if err != nil {
		t.Fatalf("read the compute: %v", err)
	}

	if _, err := a.MarkComputeStopping(t.Context(), cmp.ID, cmp.Epoch); err != nil {
		t.Fatalf("MarkComputeStopping: %v", err)
	}

	passes(t, ctl, 1)

	if _, _, revoked := access.counts(); !slices.Equal(revoked, []string{"ghs_minted-1"}) {
		t.Errorf("a compute marked stopping had %q revoked, want its token", revoked)
	}
}

// A WORKSPACE BEING SUSPENDED TAKES ITS TOKENS BACK FROM A VMM STILL RUNNING: its node
// unreachable, nothing has stopped it, and its guest gives up what it holds now rather
// than when its end is proved; its resume is given a fresh one.
func TestAWorkspaceBeingSuspendedTakesItsTokensBack(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, _ := tokenController(t)
	ws := runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.offline = map[string]bool{ctlNode: true}
	wire.mu.Unlock()

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("Request suspend: %v", err)
	}

	passes(t, ctl, 1)

	cmp, err := a.WorkspaceCompute(t.Context(), ws.CurrentCompute)
	if err != nil {
		t.Fatalf("read the compute: %v", err)
	}

	if cmp.Phase != workspace.PhaseRunning {
		t.Fatalf("the compute is %s, want still running, its node unreachable", cmp.Phase)
	}

	if _, _, revoked := access.counts(); !slices.Equal(revoked, []string{"ghs_minted-1"}) {
		t.Errorf("a workspace being suspended had %q revoked, want its running VMM's token", revoked)
	}
}

// A STOPPING CONTROLLER ASKS AGAIN EVERY REVOCATION IT STILL OWES, whatever its wait: no
// later pass of its own will.
func TestAStoppingControllerDrainsItsRevocations(t *testing.T) {
	t.Parallel()

	ctl, a, _, access, _ := tokenController(t)
	ws := runningWorkspace(t, ctl, a)

	access.setRevokeErr(errGitHubSilent)

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("Request destroy: %v", err)
	}

	passes(t, ctl, 4)

	if _, _, revoked := access.counts(); len(revoked) != 1 {
		t.Fatalf("the ended compute's token was asked to be revoked %d times, want once before the stop", len(revoked))
	}

	access.setRevokeErr(nil)

	runUntilStopped(t, ctl, "its stop", func() bool { return true })

	if _, _, revoked := access.counts(); len(revoked) != 2 {
		t.Errorf("a stopping controller asked %d revocations in all, want the owed one asked again", len(revoked))
	}
}

// A VMM BEING STOPPED GIVES UP ITS TOKENS AT ONCE, NOT WHEN ITS STOP IS PROVED: its node may
// take long to answer, and its guest may run on meanwhile.
func TestAStoppingVMMsTokensAreRevokedBeforeItsStopIsProved(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, _ := tokenController(t)
	ws := runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.stopUnproved = true
	wire.mu.Unlock()

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("Request destroy: %v", err)
	}

	passes(t, ctl, 3)

	cmp, err := a.WorkspaceCompute(t.Context(), ws.CurrentCompute)
	if err != nil {
		t.Fatalf("read the compute: %v", err)
	}

	if cmp.Phase != workspace.PhaseStopping {
		t.Fatalf("the compute is %s, want stopping, its stop unproved", cmp.Phase)
	}

	if _, _, revoked := access.counts(); !slices.Equal(revoked, []string{"ghs_minted-1"}) {
		t.Errorf("a VMM being stopped had %q revoked, want its token", revoked)
	}
}

// A DELIVERY THE NODE ANSWERED IS CONFIRMED EVEN WHEN ITS PASS WAS CANCELLED MEANWHILE: a
// stopping controller's cancellation is no word on the compute, and the token the guest
// now holds is kept, not revoked and not left to look undelivered.
func TestADeliveryAnsweredAsThePassIsCancelledIsKept(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := tokenController(t)
	runningWorkspace(t, ctl, a)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	wire.mu.Lock()
	wire.onDeliver = cancel
	wire.mu.Unlock()

	clock.advance(time.Hour - github.RepositoryTokenRenewal)

	if err := ctl.Pass(ctx); err == nil {
		t.Log("the cancelled pass reported nothing")
	}

	if n := wire.count(nodeapi.CommandWorkspaceDeliver); n != 1 {
		t.Fatalf("the renewal was delivered %d times, want once", n)
	}

	wire.mu.Lock()
	wire.onDeliver = nil
	wire.mu.Unlock()

	// A STOP NOW REVOKES NOTHING: the renewal was confirmed delivered, and the first token
	// was only replaced.
	runUntilStopped(t, ctl, "its stop", func() bool { return true })

	if _, _, revoked := access.counts(); len(revoked) != 0 {
		t.Errorf("a delivery answered as its pass was cancelled left %q revoked, want none", revoked)
	}
}

// A CLAIM READ THAT COULD NOT BE MADE DECIDES NOTHING: a renewal minted as its pass is
// cancelled is kept, undelivered, and the next pass delivers that same token rather than
// revoking it and minting another.
func TestARenewalWhoseClaimCouldNotBeReadIsDeliveredLater(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := tokenController(t)
	runningWorkspace(t, ctl, a)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	access.setOnMint(cancel)
	clock.advance(time.Hour - github.RepositoryTokenRenewal)

	if err := ctl.Pass(ctx); err == nil {
		t.Log("the cancelled pass reported nothing")
	}

	access.setOnMint(nil)

	if _, minted, revoked := access.counts(); minted != 2 || len(revoked) != 0 {
		t.Fatalf("the cancelled pass minted %d tokens and revoked %q, want the renewal minted and kept", minted,
			revoked)
	}

	clock.advance(30 * time.Second)
	passes(t, ctl, 1)

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); !slices.Equal(got, []string{"ghs_minted-2"}) {
		t.Errorf("the next pass delivered %q, want the renewal minted before", got)
	}

	if _, minted, revoked := access.counts(); minted != 2 || len(revoked) != 0 {
		t.Errorf("the next pass left %d minted and %q revoked, want the same renewal and nothing revoked", minted,
			revoked)
	}
}

// A NODE THAT QUOTES THE TOKEN IT WAS SENT NEVER PUTS IT IN THE LEDGER OR AN ERROR: a
// start's refusal is recorded, and a delivery's failure returned, with the token scrubbed.
func TestANodeQuotingItsTokenReachesNoLedgerAndNoError(t *testing.T) {
	t.Parallel()

	t.Run("a start", func(t *testing.T) {
		t.Parallel()

		ctl, a, wire, _, _ := tokenController(t)
		g := publishedGoldenThrough(t, ctl, a)

		wire.mu.Lock()
		wire.echoToken = true
		wire.mu.Unlock()

		ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
			Repository: "acme/web", Name: "quoted", GoldenID: g.ID, By: "test"})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		err = ctl.Pass(t.Context())
		if err != nil && strings.Contains(err.Error(), "ghs_minted-1") {
			t.Errorf("the pass's error quotes the token: %v", err)
		}

		computes, err := a.WorkspaceComputesOf(t.Context(), ws.ID)
		if err != nil || len(computes) == 0 {
			t.Fatalf("the workspace's computes = %d (%v)", len(computes), err)
		}

		refused := computes[0]
		if refused.Phase != workspace.PhaseRefused || !strings.Contains(refused.Detail, "[redacted]") ||
			strings.Contains(refused.Detail, "ghs_minted-1") {
			t.Errorf("the refused start is %s, recorded %q: want refused, the token scrubbed", refused.Phase,
				refused.Detail)
		}
	})

	t.Run("a delivery", func(t *testing.T) {
		t.Parallel()

		ctl, a, wire, _, clock := tokenController(t)
		runningWorkspace(t, ctl, a)

		wire.mu.Lock()
		wire.echoToken = true
		wire.mu.Unlock()

		clock.advance(time.Hour - github.RepositoryTokenRenewal)

		err := ctl.Pass(t.Context())
		if err == nil || !strings.Contains(err.Error(), "[redacted]") || strings.Contains(err.Error(), "ghs_minted-2") {
			t.Errorf("the failed delivery's error = %v, want the node's answer with the token scrubbed", err)
		}
	})
}

// A START WHOSE OWNER WAS RECORDED BY GITHUB'S IDS WAITS WHEN NO WORKSPACES APP IS LEFT TO
// ASK, as it does when GitHub does not answer: it never starts without GitHub's word.
func TestAStartWaitsWhenNoWorkspacesAppIsLeft(t *testing.T) {
	t.Parallel()

	ctl, a, wire, _, clock := tokenController(t)
	g := publishedGoldenThrough(t, ctl, a)

	if _, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "appless", GoldenID: g.ID, By: "test"}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	appless, err := workspacectl.New(a, wire, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, ctlDeployment, nil,
		workspacectl.WithClock(clock.now))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	passes(t, appless, 3)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
		t.Errorf("a controller with no workspaces App sent a recorded owner's start %d times", n)
	}
}

// A DELIVERY ANSWERED AFTER ITS COMPUTE MOVED ON IS REVOKED, NOT KEPT: the claim is read
// again once the node answers, so a controller replaced, or a VMM being stopped, while the
// node held the command leaves no token it handed over behind.
func TestADeliveryAnsweredAfterItsComputeMovedOnIsRevoked(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := tokenController(t)
	ws := runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.onDeliver = func() {
		cmp, err := a.WorkspaceCompute(t.Context(), ws.CurrentCompute)
		if err != nil {
			t.Errorf("read the compute: %v", err)

			return
		}

		if _, err := a.MarkComputeStopping(t.Context(), cmp.ID, cmp.Epoch); err != nil {
			t.Errorf("stop the compute while the node holds its delivery: %v", err)
		}
	}
	wire.mu.Unlock()

	clock.advance(time.Hour - github.RepositoryTokenRenewal)
	passes(t, ctl, 1)

	if n := wire.count(nodeapi.CommandWorkspaceDeliver); n != 1 {
		t.Fatalf("the renewal was delivered %d times, want once", n)
	}

	if _, _, revoked := access.counts(); !slices.Contains(revoked, "ghs_minted-2") ||
		!slices.Contains(revoked, "ghs_minted-1") {
		t.Errorf("a delivery answered after its compute moved on left %q revoked, want both its tokens", revoked)
	}
}

// A RENEWAL MINTED AS ITS COMPUTE MOVES ON IS NEVER DELIVERED, AND EVERY TOKEN OF THE
// COMPUTE GOES IN THAT PASS: the claim's read proves the VMM no longer its running
// workspace's, so the token its guest holds is revoked with the renewal, not left for a
// later pass a stopping controller may never run.
func TestARenewalMintedAsItsComputeMovesOnRevokesEveryToken(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := tokenController(t)
	ws := runningWorkspace(t, ctl, a)

	access.setOnMint(func() {
		cmp, err := a.WorkspaceCompute(t.Context(), ws.CurrentCompute)
		if err != nil {
			t.Errorf("read the compute: %v", err)

			return
		}

		if _, err := a.MarkComputeStopping(t.Context(), cmp.ID, cmp.Epoch); err != nil {
			t.Errorf("stop the compute while it is minted for: %v", err)
		}
	})

	clock.advance(time.Hour - github.RepositoryTokenRenewal)

	if err := ctl.Pass(t.Context()); err == nil {
		t.Error("the fenced renewal's pass reported nothing")
	}

	access.setOnMint(nil)

	if n := wire.count(nodeapi.CommandWorkspaceDeliver); n != 0 {
		t.Errorf("a renewal minted as its compute moved on was delivered %d times", n)
	}

	if _, _, revoked := access.counts(); !slices.Contains(revoked, "ghs_minted-1") ||
		!slices.Contains(revoked, "ghs_minted-2") {
		t.Errorf("the pass revoked %q, want the guest's token and the renewal", revoked)
	}
}

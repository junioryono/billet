package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// errGitHubSilent is GitHub not answering, which says nothing of the owner.
var errGitHubSilent = errors.New("github: GitHub did not answer in full")

// ONLY GITHUB'S LATEST WORD DECIDES WHETHER A START GOES AHEAD WITHOUT A TOKEN: an owner
// refused once, whose start was not attempted, is asked again once its wait is over,
// and a GitHub that does not answer then holds the start, however the earlier refusal
// read, through every pass of its wait.
func TestAStaleRefusalNeverStartsAWorkspaceGitHubCouldNotAnswerFor(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := tokenController(t)
	g := publishedGoldenThrough(t, ctl, a)

	access.set(fmt.Errorf("github: proved: %w", github.ErrNoWriteAccess))

	wire.mu.Lock()
	wire.unattempted = true
	wire.mu.Unlock()

	ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "stale", GoldenID: g.ID, By: "test"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 1)

	if got := wire.tokensSent(nodeapi.CommandWorkspaceLaunch); len(got) == 0 || got[0] != "" {
		t.Fatalf("a refused owner's start was sent %q, want once without a token", got)
	}

	wire.mu.Lock()
	wire.unattempted = false
	wire.mu.Unlock()

	access.set(errGitHubSilent)
	clock.advance(github.RepositoryTokenRenewal + time.Second)

	sent := wire.count(nodeapi.CommandWorkspaceLaunch)

	passes(t, ctl, 1)
	clock.advance(time.Second)
	passes(t, ctl, 2)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch) - sent; n != 0 {
		t.Errorf("a start GitHub could not answer about was sent %d times on an earlier refusal", n)
	}

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateCreating {
		t.Errorf("the workspace is %s, %v, want it waiting to start", got.State, err)
	}
}

// A FAULT THAT PERSISTS IS ASKED ABOUT LESS OFTEN: thirty seconds, then a minute, so a
// GitHub that does not answer, or a repository renamed under a workspace, costs few
// proofs, and each costs several of GitHub's reads.
func TestARepeatedFaultWaitsLongerEachTime(t *testing.T) {
	t.Parallel()

	ctl, a, _, access, clock := tokenController(t)
	runningWorkspace(t, ctl, a)

	access.set(errGitHubSilent)
	clock.advance(time.Hour - github.RepositoryTokenRenewal)

	attempts := func() int {
		n, _, _ := access.counts()

		return n
	}

	passes(t, ctl, 1)
	first := attempts()

	clock.advance(31 * time.Second)
	passes(t, ctl, 1)

	if got := attempts(); got != first+1 {
		t.Fatalf("after its first wait the mint was asked %d more times, want once", got-first)
	}

	clock.advance(31 * time.Second)
	passes(t, ctl, 1)

	if got := attempts(); got != first+1 {
		t.Errorf("thirty seconds after a second failure the mint was asked again; it waits a minute")
	}

	clock.advance(30 * time.Second)
	passes(t, ctl, 1)

	if got := attempts(); got != first+2 {
		t.Errorf("a minute after a second failure the mint was asked %d more times, want once", got-first-1)
	}
}

// A REVOCATION GITHUB DID NOT CONFIRM IS ASKED AGAIN, AFTER A WAIT, UNTIL IT IS: a token
// copied out of a guest that ended must not outlive it, and a GitHub that does not
// answer is not asked every pass.
func TestARevocationGitHubDidNotConfirmIsAskedAgain(t *testing.T) {
	t.Parallel()

	ctl, a, _, access, clock := tokenController(t)
	ws := runningWorkspace(t, ctl, a)

	access.setRevokeErr(errGitHubSilent)

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("Request destroy: %v", err)
	}

	passes(t, ctl, 4)

	_, _, revoked := access.counts()
	if len(revoked) != 1 || revoked[0] != "ghs_minted-1" {
		t.Fatalf("the ended compute's token was asked to be revoked %q, want once", revoked)
	}

	passes(t, ctl, 2)

	if _, _, again := access.counts(); len(again) != 1 {
		t.Errorf("an unconfirmed revocation was asked %d times within its wait", len(again))
	}

	access.setRevokeErr(nil)
	clock.advance(31 * time.Second)
	passes(t, ctl, 1)

	clock.advance(time.Hour)
	passes(t, ctl, 1)

	if _, _, all := access.counts(); !slices.Equal(all, []string{"ghs_minted-1", "ghs_minted-1"}) {
		t.Errorf("the revocations asked were %q, want the first, then once more after its wait, then none", all)
	}
}

// A COMPUTE PROVED GONE IN A PASS HAS ITS TOKEN REVOKED IN THAT PASS: a start whose
// answer was lost, then answered with its VMM gone, does not keep a token its guest may
// have copied out until the next pass, or past a controller that stops before it.
func TestATokenOfAComputeEndedInAPassIsRevokedInThatPass(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, _ := tokenController(t)
	g := publishedGoldenThrough(t, ctl, a)

	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	if _, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "lost", GoldenID: g.ID, By: "test"}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 1)

	wire.mu.Lock()
	wire.loseLaunch, wire.launchStopped = false, true
	wire.mu.Unlock()

	passes(t, ctl, 1)

	if _, _, revoked := access.counts(); !slices.Equal(revoked, []string{"ghs_minted-1"}) {
		t.Errorf("in the pass its compute was proved gone, the token revoked was %q, want its one", revoked)
	}
}

// A RENEWAL MINTED WHILE ITS COMPUTE MOVED ON IS NEVER DELIVERED, AND IS REVOKED: the
// delivery is fenced by a write transaction, under the controller's claim, so a
// controller a successor replaced, or a compute stopped while GitHub was asked, hands no
// guest the token minted meanwhile.
func TestARenewalMintedWhileItsComputeMovedOnIsRevokedNotDelivered(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock := tokenController(t)
	ws := runningWorkspace(t, ctl, a)

	access.setOnMint(func() {
		cmp, err := a.WorkspaceCompute(context.Background(), ws.CurrentCompute)
		if err != nil {
			t.Errorf("read the compute: %v", err)

			return
		}

		if _, err := a.MarkComputeStopping(context.Background(), cmp.ID, cmp.Epoch); err != nil {
			t.Errorf("stop the compute while it is minted for: %v", err)
		}
	})

	clock.advance(time.Hour - github.RepositoryTokenRenewal)
	passes(t, ctl, 1)

	if n := wire.count(nodeapi.CommandWorkspaceDeliver); n != 0 {
		t.Errorf("a token minted while its compute moved on was delivered %d times", n)
	}

	if _, minted, revoked := access.counts(); minted != 2 || !slices.Contains(revoked, "ghs_minted-2") {
		t.Errorf("%d tokens minted and %q revoked, want the second revoked", minted, revoked)
	}
}

// WHAT AN OWNER IS SHOWN IS WRITTEN AGAIN WHILE THE LEDGER SAYS OTHERWISE: a refusal
// whose write was lost, or cleared from under the controller, does not leave the owner
// reading that nothing is wrong for an hour.
func TestTheRefusalShownIsWrittenAgainUntilTheLedgerSaysIt(t *testing.T) {
	t.Parallel()

	ctl, a, _, access, clock := tokenController(t)
	ws := runningWorkspace(t, ctl, a)

	access.set(github.ErrNoWriteAccess)
	clock.advance(time.Hour - github.RepositoryTokenRenewal)
	passes(t, ctl, 1)

	if err := a.SetWorkspaceTokenRefusal(t.Context(), ws.ID, ""); err != nil {
		t.Fatalf("clear the refusal from under the controller: %v", err)
	}

	passes(t, ctl, 1)

	if why := tokenRefusalOf(t, a, ws.ID); why != workspace.TokenNoWriteAccess {
		t.Errorf("after its refusal was cleared from under it the workspace says %q, want it written again", why)
	}
}

// A CONTROLLER THAT STOPS REVOKES EVERY TOKEN IT MINTED AND NEVER PROVED DELIVERED: no
// later pass of its own will carry the start or the renewal out.
func TestAStoppingControllerRevokesWhatItNeverDelivered(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, _ := tokenController(t)
	g := publishedGoldenThrough(t, ctl, a)

	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	if _, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "stopped", GoldenID: g.ID, By: "test"}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		ctl.Run(ctx)
	}()

	deadline := time.Now().Add(30 * time.Second)

	for wire.count(nodeapi.CommandWorkspaceLaunch) == 0 {
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatal("the controller never sent the start")
		}

		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	<-done

	if _, _, revoked := access.counts(); !slices.Equal(revoked, []string{"ghs_minted-1"}) {
		t.Errorf("a stopped controller revoked %q, want the token its lost start carried", revoked)
	}
}

package e2e

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// guestToken waits until the guest of workspace's running VMM holds a repository token
// for which accept is true, handed by a start when byStart and by a renewal otherwise,
// and answers it: what installed it is part of what is asserted, so a renewal can never
// stand in for the token a start was to carry.
func guestToken(t *testing.T, host *simulated.Host, ws string, what string, byStart bool,
	accept func(agentauth.RepositoryToken) bool,
) agentauth.RepositoryToken {
	t.Helper()

	var got agentauth.RepositoryToken

	// READ FROM WHAT THE HOST WAS EVER HANDED, not what it holds now, so a renewal that
	// replaced the start's token before this looked does not hide it.
	waitUntil(t, what, func() bool {
		for _, it := range host.RepositoryTokensOf(ws) {
			if it.ByStart == byStart && accept(it.Token) {
				got = it.Token

				return true
			}
		}

		return false
	})

	return got
}

// A WORKSPACE'S GUEST HOLDS ITS REPOSITORY TOKEN FROM ITS START, AND THE NEXT BEFORE THE
// LAST REACHES ITS RENEWAL POINT, OVER THE REAL WIRE (#1001): the control plane mints,
// the launch carries the token to the node and the node to its backend; a renewal is a
// deliver the node hands the running guest; a suspend ends the VMM and revokes every
// token it was given; and the resumed workspace starts with a fresh one. Each token the
// guest holds is named by its place in what was minted, so a renewal can never stand in
// for the token a start carried.
func TestAWorkspacesTokenReachesItsGuestAndIsRenewed(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}
	// EIGHT SECONDS PAST ITS RENEWAL POINT: long enough to see each token in the guest
	// before the next replaces it, short enough that a renewal falls due in the test.
	access := &renewingWriteAccess{life: 8 * time.Second}

	s := newStack(t, append(workspaceStackOpts(host, gate), withWriteAccess(access))...)
	stop := s.run(t)
	defer stop()

	golden := buildGolden(t, s)
	ctl := s.scheduler.Workspaces()

	ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
		Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: "tokened",
		GoldenID: golden.ID, By: "octocat",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	ws = awaitWorkspace(t, s, ws.ID, workspace.StateRunning)

	mintedAt := func(i int) string {
		t.Helper()

		var bearer string

		waitUntil(t, "token "+strconv.Itoa(i)+" to be minted", func() bool {
			if all := access.mints(); len(all) > i {
				bearer = all[i]

				return true
			}

			return false
		})

		return bearer
	}

	// THE FIRST TOKEN MINTED IS THE ONE THE START CARRIED INTO THE GUEST.
	first := guestToken(t, host, ws.ID, "the guest to hold the token its start carried", true,
		func(tok agentauth.RepositoryToken) bool { return tok.Token.Reveal() == mintedAt(0) })

	if first.Repository != "acme/test" || first.Validate() != nil {
		t.Fatalf("the guest was handed %s", first)
	}

	// RENEWED: the second token minted, in the running guest.
	renewed := guestToken(t, host, ws.ID, "the guest to hold the renewed token", false,
		func(tok agentauth.RepositoryToken) bool { return tok.Token.Reveal() == mintedAt(1) })

	if !renewed.Expiration.After(first.Expiration) {
		t.Errorf("the renewal handed a token expiring %s, not after the first's %s", renewed.Expiration,
			first.Expiration)
	}

	if got := workspaceIn(t, s, ws.ID); got.State != workspace.StateRunning || got.TokenRefusal != "" {
		t.Fatalf("a renewed workspace is %s (%q)", got.State, got.TokenRefusal)
	}

	// SUSPENDED: its VMM ends, and so does EVERY token it was given, the first included,
	// since a renewal revokes nothing and each may have been copied out of the guest.
	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("request suspend: %v", err)
	}

	awaitWorkspace(t, s, ws.ID, workspace.StateSuspended)

	given := access.mints()

	waitUntil(t, "every token the suspended VMM was given to be revoked", func() bool {
		revoked := access.revocations()

		for _, bearer := range given {
			if !slices.Contains(revoked, bearer) {
				return false
			}
		}

		return true
	})

	// RESUMED: the first token minted after the suspend, never one the suspended VMM held.
	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("request resume: %v", err)
	}

	awaitWorkspace(t, s, ws.ID, workspace.StateRunning)

	resumed := guestToken(t, host, ws.ID, "the resumed guest to hold the token its resume carried", true,
		func(tok agentauth.RepositoryToken) bool { return tok.Token.Reveal() == mintedAt(len(given)) })

	if slices.Contains(given, resumed.Token.Reveal()) {
		t.Fatalf("the resumed guest holds %s, a token the VMM it was suspended from was given", resumed)
	}
}

package e2e

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/provider/simulated"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// guestToken waits until the guest of workspace's running VMM holds a repository token
// for which accept is true, and answers it.
func guestToken(t *testing.T, host *simulated.Host, ws string, what string,
	accept func(agentauth.RepositoryToken) bool,
) agentauth.RepositoryToken {
	t.Helper()

	var got agentauth.RepositoryToken

	waitUntil(t, what, func() bool {
		tok, ok := host.RepositoryToken(ws)
		if ok && accept(tok) {
			got = tok

			return true
		}

		return false
	})

	return got
}

// A WORKSPACE'S GUEST HOLDS ITS REPOSITORY TOKEN FROM ITS START, AND THE NEXT BEFORE THE
// LAST REACHES ITS RENEWAL POINT, OVER THE REAL WIRE (#1001): the control plane mints,
// the launch carries the token to the node and the node to its backend; a renewal is a
// deliver the node hands the running guest; a suspend ends the VMM and revokes every
// token it was given; and the resumed workspace starts with a fresh one.
func TestAWorkspacesTokenReachesItsGuestAndIsRenewed(t *testing.T) {
	host := simulated.NewHost()
	gate := &gatedProvider{}
	access := &renewingWriteAccess{life: 2 * time.Second}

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

	first := guestToken(t, host, ws.ID, "the guest to hold its first token", func(agentauth.RepositoryToken) bool {
		return true
	})

	if first.Repository != "acme/test" || !strings.HasPrefix(first.Token.Reveal(), "ghs_e2e-") ||
		first.Validate() != nil {
		t.Fatalf("the guest was handed %s", first)
	}

	// RENEWED, BEFORE ITS RENEWAL POINT IS LONG PAST: a new token, in the running guest.
	renewed := guestToken(t, host, ws.ID, "the guest to hold a renewed token", func(tok agentauth.RepositoryToken) bool {
		return tok.Token.Reveal() != first.Token.Reveal()
	})

	if !renewed.Expiration.After(first.Expiration) {
		t.Errorf("the renewal handed a token expiring %s, not after the first's %s", renewed.Expiration,
			first.Expiration)
	}

	if got := workspaceIn(t, s, ws.ID); got.State != workspace.StateRunning || got.TokenRefusal != "" {
		t.Fatalf("a renewed workspace is %s (%q)", got.State, got.TokenRefusal)
	}

	// SUSPENDED: its VMM ends, and so does every token it was given.
	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestSuspend, "octocat"); err != nil {
		t.Fatalf("request suspend: %v", err)
	}

	awaitWorkspace(t, s, ws.ID, workspace.StateSuspended)

	waitUntil(t, "the suspended VMM's tokens to be revoked", func() bool {
		return slices.Contains(access.revocations(), renewed.Token.Reveal())
	})

	// RESUMED: a fresh token, never one the suspended VMM was given.
	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestResume, "octocat"); err != nil {
		t.Fatalf("request resume: %v", err)
	}

	awaitWorkspace(t, s, ws.ID, workspace.StateRunning)

	resumed := guestToken(t, host, ws.ID, "the resumed guest to hold a token", func(agentauth.RepositoryToken) bool {
		return true
	})

	for _, revoked := range access.revocations() {
		if resumed.Token.Reveal() == revoked {
			t.Fatalf("the resumed guest holds %s, a token revoked with the VMM it was suspended from", resumed)
		}
	}
}

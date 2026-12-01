package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspacectl"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// fakeSets opens every workspace's secrets as entries, or answers err.
type fakeSets struct {
	mu      sync.Mutex
	entries []workspacesecret.Delivered
	err     error
	opened  int
}

func (f *fakeSets) OpenWorkspaceSecrets(context.Context, string) ([]workspacesecret.Delivered, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.opened++

	return f.entries, f.err
}

func (f *fakeSets) set(entries []workspacesecret.Delivered, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.entries, f.err = entries, err
}

func twoSecrets() []workspacesecret.Delivered {
	return []workspacesecret.Delivered{
		{Target: workspacesecret.TargetEnv, Name: "API_KEY", Value: workspacesecret.NewValue([]byte("v-delivered"))},
		{Target: workspacesecret.TargetFile, Name: "api/.env", Value: workspacesecret.NewValue([]byte("A=1"))},
	}
}

// secretsController is tokenController delivering secrets fakeSets opens, under a
// controller claim of its own, so its sets are numbered.
func secretsController(t *testing.T) (*workspacectl.Controller, *alloc.Allocator, *scriptedWire, *tokenAccess,
	*tokenClock, *fakeSets, int64,
) {
	t.Helper()

	clock := &tokenClock{t: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	access := &tokenAccess{clock: clock}
	sets := &fakeSets{entries: twoSecrets()}

	ctl, a, wire, db, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
		workspacectl.WithWriteAccess(access), workspacectl.WithClock(clock.now), workspacectl.WithSecrets(sets))

	claim, err := db.ClaimController(t.Context(), "test", ctlDeployment)
	if err != nil {
		t.Fatalf("claim the controller: %v", err)
	}

	return ctl, a, wire, access, clock, sets, claim.Epoch
}

// setsSent is the set each command of kind carried, nil for one that carried none.
func (w *scriptedWire) setsSent(kind nodeapi.CommandKind) []*nodeapi.SecretSet {
	w.mu.Lock()
	defer w.mu.Unlock()

	var out []*nodeapi.SecretSet

	for idx := range w.asked {
		c := &w.asked[idx]
		if c.Kind != kind {
			continue
		}

		var set *nodeapi.SecretSet

		for _, d := range c.Workspace.Deliveries {
			if d.Kind == nodeapi.DeliveryWorkspaceSecrets {
				set = d.Secrets
			}
		}

		out = append(out, set)
	}

	return out
}

// names is a set's entries as "target name", in order.
func names(s *nodeapi.SecretSet) string {
	if s == nil {
		return "<no set>"
	}

	var out []string
	for _, e := range s.Entries {
		out = append(out, e.Target+" "+e.Name)
	}

	return strings.Join(out, ", ")
}

// A WORKSPACE STARTS WITH ITS SECRETS BESIDE ITS TOKEN (#1008), opened when its start is
// made and numbered under the controller's claim; the guest holding them is recorded in
// the audit by its names alone; and each renewal carries the set again, with the token,
// on a command only a node at the secrets' wire is sent.
func TestAStartCarriesItsSecretsAndEachRenewalCarriesThemAgain(t *testing.T) {
	t.Parallel()

	ctl, a, wire, _, clock, _, epoch := secretsController(t)
	ws := runningWorkspace(t, ctl, a)

	launched := wire.setsSent(nodeapi.CommandWorkspaceLaunch)
	if len(launched) != 1 || names(launched[0]) != "env API_KEY, file api/.env" || launched[0].Epoch != epoch ||
		string(*launched[0].Entries[0].Value) != "v-delivered" {
		t.Fatalf("the launch carried %v, want both secrets under epoch %d", launched, epoch)
	}

	if got := wire.tokensSent(nodeapi.CommandWorkspaceLaunch); len(got) != 1 || got[0] == "" {
		t.Errorf("the launch carried the set without the token it rides: %q", got)
	}

	events, err := a.SecretEvents(t.Context(), nil, 10)
	if err != nil {
		t.Fatal(err)
	}

	delivered := false

	for _, e := range events {
		if e.Kind == alloc.SecretEventDeliver && e.Workspace == ws.ID {
			delivered = true

			if !strings.Contains(e.Detail, "env API_KEY") || strings.Contains(e.Detail, "v-delivered") {
				t.Errorf("the delivery was recorded as %q", e.Detail)
			}
		}
	}

	if !delivered {
		t.Errorf("the set the guest holds was not recorded in the audit: %+v", events)
	}

	clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, ctl, 2)

	renewed := wire.setsSent(nodeapi.CommandWorkspaceDeliver)
	if len(renewed) != 1 || names(renewed[0]) != "env API_KEY, file api/.env" ||
		renewed[0].Sequence <= launched[0].Sequence {
		t.Fatalf("the renewal carried %v, want the set again, numbered after the start's", renewed)
	}

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); len(got) != 1 || got[0] == "" {
		t.Errorf("the renewal carried the set without its token: %q", got)
	}

	wire.mu.Lock()
	floor := wire.floors[nodeapi.CommandWorkspaceDeliver]
	wire.mu.Unlock()

	if floor != nodeapi.VersionWorkspaceSecrets {
		t.Errorf("a deliver carrying a set was dispatched at floor %d, want %d", floor, nodeapi.VersionWorkspaceSecrets)
	}
}

// AN OWNER GITHUB REFUSES IS DELIVERED THE EMPTY SET, WITH NO TOKEN, UNTIL ITS GUEST IS
// PROVED CLEARED, and only then left alone; a controller that started since does not know
// what the guest holds, and clears it once.
func TestARefusedOwnersSecretsAreRemovedOnce(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock, _, _ := secretsController(t)
	_ = runningWorkspace(t, ctl, a)

	access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))
	clock.advance(time.Hour - github.RepositoryTokenRenewal)

	wire.mu.Lock()
	wire.deliverFails = true
	wire.mu.Unlock()

	passes(t, ctl, 1)

	if got := wire.setsSent(nodeapi.CommandWorkspaceDeliver); len(got) != 1 || got[0] == nil ||
		len(got[0].Entries) != 0 {
		t.Fatalf("a refused owner was delivered %v, want the empty set", got)
	}

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); len(got) != 1 || got[0] != "" {
		t.Errorf("a refused owner's empty set carried a token: %q", got)
	}

	// A REMOVAL NOT ANSWERED IS ASKED AGAIN, at its own pace, before the refusal's wait.
	wire.mu.Lock()
	wire.deliverFails = false
	wire.mu.Unlock()

	clock.advance(5 * time.Minute)
	passes(t, ctl, 1)

	if n := len(wire.setsSent(nodeapi.CommandWorkspaceDeliver)); n != 2 {
		t.Fatalf("a removal not answered was asked %d times in all, want again", n)
	}

	clock.advance(5 * time.Minute)
	passes(t, ctl, 2)

	if n := len(wire.setsSent(nodeapi.CommandWorkspaceDeliver)); n != 2 {
		t.Errorf("a guest proved cleared was delivered the empty set %d times in all, want no more", n)
	}
}

// AN OWNER GITHUB DOES NOT ANSWER ABOUT KEEPS WHAT THE GUEST HOLDS: nothing is sent, the
// empty set least of all.
func TestAnUnansweredOwnerKeepsTheSecretsTheGuestHolds(t *testing.T) {
	t.Parallel()

	ctl, a, wire, access, clock, _, _ := secretsController(t)
	_ = runningWorkspace(t, ctl, a)

	access.set(errors.New("github: the installation's token could not be minted: timeout"))
	clock.advance(time.Hour - github.RepositoryTokenRenewal)
	passes(t, ctl, 3)

	if got := wire.setsSent(nodeapi.CommandWorkspaceDeliver); len(got) != 0 {
		t.Errorf("an owner GitHub did not answer about was delivered %v", got)
	}
}

// A SET THAT CANNOT BE OPENED NOW MAKES A START WAIT, never start without it; a union the
// rules refuse whole starts with the empty set.
func TestASetThatCannotBeOpenedWaitsAndOneRefusedWholeIsEmpty(t *testing.T) {
	t.Parallel()

	t.Run("could not tell", func(t *testing.T) {
		t.Parallel()

		ctl, a, wire, _, _, sets, _ := secretsController(t)
		sets.set(nil, errors.New("the key service did not answer"))

		g := publishedGoldenThrough(t, ctl, a)

		if _, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
			Repository: "acme/web", Name: "waits", GoldenID: g.ID, By: "test"}); err != nil {
			t.Fatalf("Create: %v", err)
		}

		passes(t, ctl, 3)

		if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
			t.Fatalf("a start whose set could not be opened was sent %d times", n)
		}

		sets.set(twoSecrets(), nil)
		passes(t, ctl, 2)

		if got := wire.setsSent(nodeapi.CommandWorkspaceLaunch); len(got) != 1 || len(got[0].Entries) != 2 {
			t.Errorf("the start once the set opened carried %v", got)
		}
	})

	t.Run("refused whole", func(t *testing.T) {
		t.Parallel()

		ctl, a, wire, _, _, sets, _ := secretsController(t)
		sets.set(nil, fmt.Errorf("%w: past its bound", alloc.ErrSecretRefused))
		_ = runningWorkspace(t, ctl, a)

		if got := wire.setsSent(nodeapi.CommandWorkspaceLaunch); len(got) != 1 || got[0] == nil ||
			len(got[0].Entries) != 0 {
			t.Errorf("a start whose union is refused whole carried %v, want the empty set", got)
		}
	})
}

// A NODE A VERSION BEHIND IS SENT NO SET, and its running workspaces' tokens are renewed
// as they were, on the token's own wire, through a server-first upgrade.
func TestANodeBelowTheSecretsWireStillHasItsTokensRenewed(t *testing.T) {
	t.Parallel()

	ctl, a, wire, _, clock, sets, _ := secretsController(t)
	_ = runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspaceSecrets - 1}
	wire.mu.Unlock()

	opened := sets.opened

	clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, ctl, 2)

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); len(got) != 1 || got[0] == "" {
		t.Fatalf("a node a version behind was renewed %q, want its token", got)
	}

	if got := wire.setsSent(nodeapi.CommandWorkspaceDeliver); len(got) != 1 || got[0] != nil {
		t.Errorf("a node a version behind was sent %v, want no set", got)
	}

	wire.mu.Lock()
	floor := wire.floors[nodeapi.CommandWorkspaceDeliver]
	wire.mu.Unlock()

	if floor != nodeapi.VersionRepositoryToken {
		t.Errorf("a token alone was dispatched at floor %d, want the token's %d", floor, nodeapi.VersionRepositoryToken)
	}

	if sets.opened != opened {
		t.Errorf("a set a node cannot take was opened %d times", sets.opened-opened)
	}
}

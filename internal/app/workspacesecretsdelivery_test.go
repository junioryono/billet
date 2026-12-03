package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/github"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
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

// secretsFixture is a controller delivering secrets, and what a test steers it by.
type secretsFixture struct {
	ctl    *workspacectl.Controller
	a      *alloc.Allocator
	wire   *scriptedWire
	access *tokenAccess
	clock  *tokenClock
	sets   *fakeSets
	epoch  int64
}

// secretsController is tokenController delivering secrets fakeSets opens, under a
// controller claim of its own, so its sets are numbered.
func secretsController(t *testing.T) secretsFixture {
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

	return secretsFixture{ctl: ctl, a: a, wire: wire, access: access, clock: clock, sets: sets, epoch: claim.Epoch}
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

	f := secretsController(t)
	ctl, a, wire, clock, epoch := f.ctl, f.a, f.wire, f.clock, f.epoch
	ws := runningWorkspace(t, ctl, a)

	launched := wire.setsSent(nodeapi.CommandWorkspaceLaunch)
	if len(launched) != 1 || names(launched[0]) != "env API_KEY, file api/.env" || launched[0].Epoch != epoch ||
		string(launched[0].Entries[0].Value.Reveal()) != "v-delivered" {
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

	// AT THE TOKEN'S RECEIVER'S WIRE, which is above the secrets' (#1191).
	if floor != nodeapi.VersionTokenReceiver {
		t.Errorf("a deliver carrying a set and its token was dispatched at floor %d, want %d", floor,
			nodeapi.VersionTokenReceiver)
	}
}

// AN OWNER GITHUB REFUSES IS DELIVERED THE EMPTY SET, WITH NO TOKEN, UNTIL ITS GUEST IS
// PROVED CLEARED, and only then left alone; a controller that started since does not know
// what the guest holds, and clears it once.
func TestARefusedOwnersSecretsAreRemovedOnce(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ctl, a, wire, access, clock := f.ctl, f.a, f.wire, f.access, f.clock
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

	f := secretsController(t)
	ctl, a, wire, access, clock := f.ctl, f.a, f.wire, f.access, f.clock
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

		f := secretsController(t)
		ctl, a, wire, sets := f.ctl, f.a, f.wire, f.sets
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

		f := secretsController(t)
		ctl, a, wire, sets := f.ctl, f.a, f.wire, f.sets
		sets.set(nil, fmt.Errorf("%w: past its bound", alloc.ErrSecretRefused))
		_ = runningWorkspace(t, ctl, a)

		if got := wire.setsSent(nodeapi.CommandWorkspaceLaunch); len(got) != 1 || got[0] == nil ||
			len(got[0].Entries) != 0 {
			t.Errorf("a start whose union is refused whole carried %v, want the empty set", got)
		}
	})
}

// A NODE BELOW THE TOKEN'S RECEIVER'S WIRE IS MINTED AND HANDED NO TOKEN (#1191): its
// process would merge the token into the guest's metadata, so its running workspace goes
// without its renewal until the node is upgraded; its owner is proved without one, and its
// set handed over alone with each proof.
func TestANodeBelowTheReceiversWireIsHandedNoToken(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ctl, a, wire, clock := f.ctl, f.a, f.wire, f.clock
	ws := runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver - 1}
	wire.mu.Unlock()

	_, minted, _ := f.access.counts()
	proofs, _, _ := f.access.proved()
	delivered := len(wire.tokensSent(nodeapi.CommandWorkspaceDeliver))
	sets := len(wire.setsSent(nodeapi.CommandWorkspaceDeliver))
	started := wire.tokensSent(nodeapi.CommandWorkspaceLaunch)

	clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, ctl, 2)

	// THE TOKEN ITS START DELIVERED IS REVOKED: a node below the receiver's wire could hold
	// it only in its guest's metadata.
	if _, _, revoked := f.access.counts(); len(started) != 1 || started[0] == "" ||
		!slices.Contains(revoked, started[0]) {
		t.Errorf("the token the start delivered (%q) is not among those revoked", started)
	}

	// ITS OWNER, BY GITHUB'S IDS, OF ITS REPOSITORY, proved once.
	if n, repo, owner := f.access.proved(); n != proofs+1 || repo != ws.Repository ||
		owner != (alloc.ProvedOwner{User: ws.OwnerID, Organisation: ws.OrganisationID, Repository: ws.RepositoryID}) ||
		owner.User == 0 {
		t.Errorf("proved %d times, the latest %s for %+v; want once, %s for its owner's ids", n-proofs, repo, owner,
			ws.Repository)
	}

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); slices.ContainsFunc(got[delivered:],
		func(tok string) bool { return tok != "" }) {
		t.Fatalf("a node below the receiver's wire was handed a token: %q", got[delivered:])
	}

	if _, again, _ := f.access.counts(); again != minted {
		t.Errorf("%d tokens minted for a node below the receiver's wire", again-minted)
	}

	if sent := wire.setsSent(nodeapi.CommandWorkspaceDeliver)[sets:]; len(sent) != 1 || sent[0] == nil ||
		names(sent[0]) != "env API_KEY, file api/.env" {
		t.Errorf("a node below the receiver's wire was sent %v after its owner was proved, want the set alone", sent)
	}

	// ON THE TOKEN'S CADENCE: within it, nothing is proved or sent again.
	proofs, _, _ = f.access.proved()
	sets = len(wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	clock.advance(10 * time.Minute)
	passes(t, ctl, 3)

	if n, _, _ := f.access.proved(); n != proofs || len(wire.setsSent(nodeapi.CommandWorkspaceDeliver)) != sets {
		t.Errorf("within the token's cadence the owner was proved %d more times and sent %d more sets", n-proofs,
			len(wire.setsSent(nodeapi.CommandWorkspaceDeliver))-sets)
	}

	delivered = len(wire.tokensSent(nodeapi.CommandWorkspaceDeliver))

	// UPGRADED, IT IS RENEWED.
	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver}
	wire.mu.Unlock()

	passes(t, ctl, 1)

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); len(got) != delivered+1 || got[len(got)-1] == "" {
		t.Errorf("the node at the receiver's wire was handed %q, want its token", got[delivered:])
	}
}

// AN OWNER GITHUB REFUSES ON A NODE BELOW THE TOKEN'S RECEIVER'S WIRE KEEPS NO SECRETS
// (#1191): the owner is proved there without a token, on the token's cadence, and a refusal
// sends the empty set, which carries no token, though nothing in the ledger owed it.
func TestAnOwnerRefusedOnANodeBelowTheReceiversWireKeepsNoSecrets(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ctl, a, wire, clock := f.ctl, f.a, f.wire, f.clock
	ws := runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver - 1}
	wire.mu.Unlock()

	tokens, sets := len(wire.tokensSent(nodeapi.CommandWorkspaceDeliver)), len(wire.setsSent(nodeapi.CommandWorkspaceDeliver))
	attempts, _, _ := f.access.counts()
	proofs, _, _ := f.access.proved()

	f.access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))

	clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, ctl, 2)

	// REFUSED BY A PROOF WITHOUT A TOKEN, never by a mint.
	if again, _, _ := f.access.counts(); again != attempts {
		t.Errorf("%d mints asked for a node below the receiver's wire", again-attempts)
	}

	if n, _, _ := f.access.proved(); n <= proofs {
		t.Error("the owner on a node below the receiver's wire was never proved without a token")
	}

	sent := wire.setsSent(nodeapi.CommandWorkspaceDeliver)
	if len(sent) <= sets || sent[len(sent)-1] == nil || len(sent[len(sent)-1].Entries) != 0 {
		t.Fatalf("an owner GitHub refused on a node below the receiver's wire was sent %v, want the empty set",
			sent[sets:])
	}

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); slices.ContainsFunc(got[tokens:],
		func(tok string) bool { return tok != "" }) {
		t.Errorf("a node below the receiver's wire was handed a token: %q", got[tokens:])
	}

	if back, err := a.Workspace(t.Context(), ws.ID); err != nil || back.TokenRefusal != workspace.TokenNoWriteAccess {
		t.Errorf("the ledger records %q, %v; want the refusal shown", back.TokenRefusal, err)
	}
}

// A GUEST WHOSE GOLDEN PREDATES THE TOKEN'S RECEIVER IS MINTED NO TOKEN AGAIN, AND IS STILL
// HANDED ITS SECRETS (#1191): its node answers that the token was not taken and the set was,
// so that token is revoked, the workspace says why it has none, and its owner is proved
// again without a token, on the token's cadence, each proof carrying the current set alone,
// so a secret changed since reaches it, and a refusal and a later proof take its set away
// and give it back.
func TestAGuestThatHoldsNoTokenIsMintedNoneAgainAndKeepsItsSecretsCurrent(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ctl, a, wire, clock, access, sets := f.ctl, f.a, f.wire, f.clock, f.access, f.sets
	ws := runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.tokenUnheld = true
	wire.mu.Unlock()

	clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, ctl, 2)

	if back, err := a.Workspace(t.Context(), ws.ID); err != nil || back.TokenRefusal != "" {
		t.Fatalf("the ledger records %q, %v; want no refusal, which a controller before #1191 would read as one",
			back.TokenRefusal, err)
	}

	// THE TOKEN ITS GUEST NEVER TOOK, by its bearer, is the one revoked.
	handed := slices.DeleteFunc(wire.tokensSent(nodeapi.CommandWorkspaceDeliver), func(tok string) bool {
		return tok == ""
	})
	if len(handed) != 1 {
		t.Fatalf("the renewals carried tokens %q, want the one the guest never took", handed)
	}

	_, minted, revoked := access.counts()

	if !slices.Contains(revoked, handed[0]) {
		t.Error("the token its guest never took was not revoked")
	}

	// NOR IS THE ONE ITS START WAS ANSWERED HOLDING LEFT LIVE: a guest that holds no token
	// in its receiver could only have held it in its metadata.
	if started := wire.tokensSent(nodeapi.CommandWorkspaceLaunch); len(started) != 1 || started[0] == "" ||
		!slices.Contains(revoked, started[0]) {
		t.Errorf("the token its start delivered (%q) was not revoked", started)
	}

	// A SECRET CHANGED SINCE reaches it with the next proof, alone, and no token is minted.
	sets.set([]workspacesecret.Delivered{{Target: workspacesecret.TargetEnv, Name: "API_KEY",
		Value: workspacesecret.NewValue([]byte("v-rotated"))}}, nil)

	delivered := len(wire.tokensSent(nodeapi.CommandWorkspaceDeliver))

	clock.advance(time.Hour)
	passes(t, ctl, 2)

	if _, again, _ := access.counts(); again != minted {
		t.Errorf("%d more tokens minted for a guest that holds none", again-minted)
	}

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); slices.ContainsFunc(got[delivered:],
		func(tok string) bool { return tok != "" }) {
		t.Errorf("a guest that holds no token was handed one again: %q", got[delivered:])
	}

	sent := wire.setsSent(nodeapi.CommandWorkspaceDeliver)
	if last := sent[len(sent)-1]; last == nil || names(last) != "env API_KEY" ||
		string(last.Entries[0].Value.Reveal()) != "v-rotated" {
		t.Fatalf("after its owner was proved again the guest was sent %v, want the rotated secret", last)
	}

	// REFUSED: its set is taken away.
	access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))

	clock.advance(time.Hour)
	passes(t, ctl, 2)

	sent = wire.setsSent(nodeapi.CommandWorkspaceDeliver)
	if last := sent[len(sent)-1]; last == nil || len(last.Entries) != 0 {
		t.Fatalf("an owner refused was sent %v, want the empty set", last)
	}

	// PROVED AGAIN: its set is given back.
	access.set(nil)

	clock.advance(time.Hour)
	passes(t, ctl, 2)

	sent = wire.setsSent(nodeapi.CommandWorkspaceDeliver)
	if last := sent[len(sent)-1]; last == nil || len(last.Entries) != 1 {
		t.Fatalf("an owner proved again was sent %v, want its set back", last)
	}

	if back, err := a.Workspace(t.Context(), ws.ID); err != nil || back.TokenRefusal != "" {
		t.Errorf("after its owner was proved again the ledger records %q, %v; want no refusal", back.TokenRefusal,
			err)
	}
}

// AN OWNER ON A NODE AT THE RECOVERY WIRE, BELOW THE TOKEN'S AND THE SECRETS', IS STILL
// PROVED (#1191): a refusal is recorded, though the node can be asked to remove nothing and
// is sent no set (TestARemovalAnOldNodeCannotCarryIsSaid holds that it is said).
func TestAnOwnerOnANodeAtTheRecoveryWireIsStillProved(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ws := runningWorkspace(t, f.ctl, f.a)

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionStartOnStore}
	f.wire.mu.Unlock()

	f.access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))

	sets := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))
	proofs, _, _ := f.access.proved()

	f.clock.advance(time.Hour)
	passes(t, f.ctl, 2)

	if n, _, _ := f.access.proved(); n <= proofs {
		t.Error("the owner on a node at the recovery wire was never proved")
	}

	if got := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver)); got != sets {
		t.Errorf("a node at the recovery wire was sent %d sets", got-sets)
	}

	if back, err := f.a.Workspace(t.Context(), ws.ID); err != nil || back.TokenRefusal != workspace.TokenNoWriteAccess {
		t.Errorf("an owner refused on a node at the recovery wire is recorded %q, %v; want no_write_access",
			back.TokenRefusal, err)
	}
}

// A WORKSPACE THAT RUNS WITHOUT ITS SECRETS SAYS WHY WHERE ITS OWNER LOOKS (#1008): one
// whose golden predates the receiver names that golden to rebuild, one whose union is
// refused whole says so, and the record clears once a set is applied.
func TestAWorkspaceWithoutItsSecretsSaysWhy(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	f.wire.mu.Lock()
	f.wire.secretsNotReceived = true
	f.wire.mu.Unlock()

	ws := runningWorkspace(t, f.ctl, f.a)

	got, err := f.a.Workspace(t.Context(), ws.ID)
	if err != nil {
		t.Fatal(err)
	}

	if got.SecretsRefusal != workspace.SecretsGoldenPredates {
		t.Fatalf("a workspace whose guest runs no receiver records %q", got.SecretsRefusal)
	}

	if why := got.SecretsRefusal.Describe(got.GoldenID); !strings.Contains(why, got.GoldenID) ||
		!strings.Contains(why, "rebuild") {
		t.Errorf("its owner is shown %q, without the golden to rebuild", why)
	}

	// A SET APPLIED CLEARS IT; one refused whole says that instead.
	f.wire.mu.Lock()
	f.wire.secretsNotReceived = false
	f.wire.mu.Unlock()

	f.sets.set(nil, fmt.Errorf("%w: past its bound", alloc.ErrSecretRefused))
	f.clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 2)

	if got, err := f.a.Workspace(t.Context(), ws.ID); err != nil || got.SecretsRefusal != workspace.SecretsRefusedWhole {
		t.Errorf("a workspace whose union is refused whole records %q, %v", got.SecretsRefusal, err)
	}

	f.sets.set(twoSecrets(), nil)
	f.clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 2)

	if got, err := f.a.Workspace(t.Context(), ws.ID); err != nil || got.SecretsRefusal != "" {
		t.Errorf("a workspace holding its set still records %q, %v", got.SecretsRefusal, err)
	}
}

// A REMOVAL OWED TO A REFUSED OWNER OUTLIVES A LATER NON-ANSWER (#1008): GitHub not
// answering after its refusal is no word that the owner may write, so the guest is
// still cleared, at the removal's own pace.
func TestARefusedOwnersRemovalOutlivesALaterNonAnswer(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	_ = runningWorkspace(t, f.ctl, f.a)

	f.access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))
	f.clock.advance(time.Hour - github.RepositoryTokenRenewal)

	f.wire.mu.Lock()
	f.wire.deliverFails = true
	f.wire.mu.Unlock()

	passes(t, f.ctl, 1)

	if n := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver)); n != 1 {
		t.Fatalf("a refused owner's removal was asked %d times, want once", n)
	}

	// GITHUB STOPS ANSWERING, past the refusal's wait, while the node still does not
	// answer: the owner is asked again and nothing is decided.
	f.access.set(errors.New("github: the installation's token could not be minted: timeout"))
	f.clock.advance(github.RepositoryTokenRenewal + time.Minute)
	passes(t, f.ctl, 1)

	asked := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	// THE NODE ANSWERS AGAIN: the removal still owed is delivered.
	f.wire.mu.Lock()
	f.wire.deliverFails = false
	f.wire.mu.Unlock()

	f.clock.advance(5 * time.Minute)
	passes(t, f.ctl, 2)

	sent := f.wire.setsSent(nodeapi.CommandWorkspaceDeliver)
	if len(sent) <= asked || sent[len(sent)-1] == nil || len(sent[len(sent)-1].Entries) != 0 {
		t.Errorf("after GitHub stopped answering, the refused owner's guest was sent %v, want the empty set again",
			sent[asked:])
	}
}

// A GUEST WHOSE OLDER RULES REFUSED A SET MAY STILL HOLD AN EARLIER ONE (#1008), so it is
// never taken as cleared: a refusal of its owner afterwards still sends the empty set.
func TestARulesRefusalStillOwesARefusedOwnersRemoval(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	_ = runningWorkspace(t, f.ctl, f.a)

	// THE NEXT SET, REFUSED BY THE GUEST'S OLDER RULES, answered as not received.
	f.wire.mu.Lock()
	f.wire.secretsNotReceived = true
	f.wire.mu.Unlock()

	f.clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 2)

	asked := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))
	if asked == 0 {
		t.Fatal("no renewal carried the next set")
	}

	f.access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))
	f.clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 2)

	sent := f.wire.setsSent(nodeapi.CommandWorkspaceDeliver)
	if len(sent) <= asked || sent[len(sent)-1] == nil || len(sent[len(sent)-1].Entries) != 0 {
		t.Errorf("a refused owner whose guest may hold an earlier set was sent %v, want the empty set", sent[asked:])
	}
}

// A CONTROLLER THAT STARTED SINCE OWES THE REMOVAL THE LEDGER'S REFUSAL RECORDS, whatever
// GitHub answers it first short of proving the owner (#1008).
func TestASuccessorOwesTheRemovalTheLedgerRecords(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ws := runningWorkspace(t, f.ctl, f.a)

	if err := f.a.SetWorkspaceTokenRefusal(t.Context(), ws.ID, workspace.TokenNoWriteAccess); err != nil {
		t.Fatal(err)
	}

	// A SUCCESSOR, knowing nothing of its own, whose first ask GitHub does not answer.
	f.access.set(errors.New("github: the installation's token could not be minted: timeout"))

	successor, err := workspacectl.New(f.a, f.wire, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, ctlDeployment, nil,
		workspacectl.WithInterval(time.Hour, time.Nanosecond), workspacectl.WithWriteAccess(f.access),
		workspacectl.WithClock(f.clock.now), workspacectl.WithSecrets(f.sets))
	if err != nil {
		t.Fatal(err)
	}

	asked := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	passes(t, successor, 2)

	sent := f.wire.setsSent(nodeapi.CommandWorkspaceDeliver)
	if len(sent) <= asked || sent[len(sent)-1] == nil || len(sent[len(sent)-1].Entries) != 0 {
		t.Errorf("a successor was sent %v for a workspace the ledger records refused, want the empty set",
			sent[asked:])
	}
}

// A SET SENT WITH VALUES IN IT MAY BE HELD THOUGH ITS ANSWER WAS LOST (#1008): a guest
// once proved cleared is no longer, from the moment such a set is sent, so a refusal of
// its owner afterwards still sends the empty set.
func TestASetWhoseAnswerWasLostIsNeverTakenAsCleared(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	_ = runningWorkspace(t, f.ctl, f.a)

	// REFUSED, AND PROVED CLEARED.
	f.access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))
	f.clock.advance(time.Hour - github.RepositoryTokenRenewal)
	passes(t, f.ctl, 1)

	// PROVED AGAIN, the renewal's set sent and its answer lost.
	f.access.set(nil)

	f.wire.mu.Lock()
	f.wire.deliverFails = true
	f.wire.mu.Unlock()

	f.clock.advance(github.RepositoryTokenRenewal + time.Minute)
	passes(t, f.ctl, 1)

	sent := f.wire.setsSent(nodeapi.CommandWorkspaceDeliver)
	if len(sent) == 0 || sent[len(sent)-1] == nil || len(sent[len(sent)-1].Entries) == 0 {
		t.Fatalf("the owner proved again was sent %v, want its set", sent)
	}

	asked := len(sent)

	// REFUSED AGAIN, the node answering: the empty set is owed.
	f.wire.mu.Lock()
	f.wire.deliverFails = false
	f.wire.mu.Unlock()

	f.access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))
	f.clock.advance(time.Hour)
	passes(t, f.ctl, 2)

	sent = f.wire.setsSent(nodeapi.CommandWorkspaceDeliver)
	if len(sent) <= asked || sent[len(sent)-1] == nil || len(sent[len(sent)-1].Entries) != 0 {
		t.Errorf("a refused owner whose guest may hold a set whose answer was lost was sent %v, want the empty set",
			sent[asked:])
	}
}

// A SUCCESSOR WITH NO REFUSAL RECORDED OWES NOTHING: it sends no empty set to a guest
// whose owner nothing refused.
func TestASuccessorWithNoRefusalOwesNothing(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	_ = runningWorkspace(t, f.ctl, f.a)

	f.access.set(errors.New("github: the installation's token could not be minted: timeout"))

	successor, err := workspacectl.New(f.a, f.wire, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, ctlDeployment, nil,
		workspacectl.WithInterval(time.Hour, time.Nanosecond), workspacectl.WithWriteAccess(f.access),
		workspacectl.WithClock(f.clock.now), workspacectl.WithSecrets(f.sets))
	if err != nil {
		t.Fatal(err)
	}

	asked := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	passes(t, successor, 2)

	if sent := f.wire.setsSent(nodeapi.CommandWorkspaceDeliver); len(sent) != asked {
		t.Errorf("a successor with no refusal recorded sent %v", sent[asked:])
	}
}

// A SUCCESSOR ASKS GITHUB BEFORE IT SENDS A REMOVAL THE LEDGER'S RECORD OWES (#1008): a
// refusal the ledger kept past a proof (its clear is written only once a token is
// delivered) never strips a proved owner's guest; the owner is proved, and its set sent.
func TestASuccessorWhoseOwnerGitHubProvesSendsNoRemoval(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ws := runningWorkspace(t, f.ctl, f.a)

	if err := f.a.SetWorkspaceTokenRefusal(t.Context(), ws.ID, workspace.TokenNoWriteAccess); err != nil {
		t.Fatal(err)
	}

	successor, err := workspacectl.New(f.a, f.wire, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, ctlDeployment, nil,
		workspacectl.WithInterval(time.Hour, time.Nanosecond), workspacectl.WithWriteAccess(f.access),
		workspacectl.WithClock(f.clock.now), workspacectl.WithSecrets(f.sets))
	if err != nil {
		t.Fatal(err)
	}

	asked := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	passes(t, successor, 2)

	for _, set := range f.wire.setsSent(nodeapi.CommandWorkspaceDeliver)[asked:] {
		if set == nil || len(set.Entries) == 0 {
			t.Errorf("a successor whose owner GitHub proves sent %v, want only the owner's set", set)
		}
	}
}

// AN OWNER GITHUB PROVED, THOUGH ITS TOKEN CAME BACK WITH ANOTHER GRANT, OWES NO REMOVAL
// (#1008): a successor whose ledger records a refusal sends no empty set, and the
// refusal is cleared at the proof, with no token delivered.
func TestAnOwnerProvedThroughAScopeMismatchOwesNoRemoval(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ws := runningWorkspace(t, f.ctl, f.a)

	if err := f.a.SetWorkspaceTokenRefusal(t.Context(), ws.ID, workspace.TokenNoWriteAccess); err != nil {
		t.Fatal(err)
	}

	f.access.set(fmt.Errorf("%w: the token reaches every repository", github.ErrScopeMismatch))

	successor, err := workspacectl.New(f.a, f.wire, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, ctlDeployment, nil,
		workspacectl.WithInterval(time.Hour, time.Nanosecond), workspacectl.WithWriteAccess(f.access),
		workspacectl.WithClock(f.clock.now), workspacectl.WithSecrets(f.sets))
	if err != nil {
		t.Fatal(err)
	}

	asked := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	passes(t, successor, 2)

	for _, set := range f.wire.setsSent(nodeapi.CommandWorkspaceDeliver)[asked:] {
		if set != nil && len(set.Entries) == 0 {
			t.Errorf("an owner proved through a scope mismatch was sent the empty set")
		}
	}

	back, err := f.a.Workspace(t.Context(), ws.ID)
	if err != nil || back.TokenRefusal != "" {
		t.Errorf("the ledger still records %q after the owner was proved, %v; want it cleared at the proof",
			back.TokenRefusal, err)
	}
}

// A REFUSED OWNER'S REMOVAL NO NODE CAN CARRY IS SAID, AND STAYS OWED (#1008): a node
// rolled back below the secrets' wire may still run a guest holding a set, which it
// cannot be asked to clear, so the controller says so as an error rather than nothing.
func TestARemovalAnOldNodeCannotCarryIsSaid(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ws := runningWorkspace(t, f.ctl, f.a)

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspaceSecrets - 1}
	f.wire.mu.Unlock()

	// GITHUB'S REFUSAL, asked without a token for a node below the token's receiver's wire
	// (#1191), and nothing recorded in the ledger before it.
	f.access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))

	var logged bytes.Buffer

	ctl, err := workspacectl.New(f.a, f.wire, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, ctlDeployment,
		slog.New(slog.NewTextHandler(&logged, nil)), workspacectl.WithInterval(time.Hour, time.Nanosecond),
		workspacectl.WithWriteAccess(f.access), workspacectl.WithClock(f.clock.now), workspacectl.WithSecrets(f.sets))
	if err != nil {
		t.Fatal(err)
	}

	passes(t, ctl, 1)

	if !strings.Contains(logged.String(), "too old to be asked to remove its secrets") ||
		!strings.Contains(logged.String(), "workspace="+ws.ID) {
		t.Errorf("a refused owner on a node below the secrets' wire said nothing of its removal:\n%s", logged.String())
	}

	if got := f.wire.setsSent(nodeapi.CommandWorkspaceDeliver); slices.ContainsFunc(got,
		func(s *nodeapi.SecretSet) bool { return s != nil }) {
		t.Errorf("a node below the secrets' wire was sent a set: %v", got)
	}
}

// A START WHOSE GUEST HOLDS NO TOKEN REVOKES IT AND KEEPS ITS SECRETS (#1191): its node
// answers token_unsupported with the start, so the token is revoked, the workspace says
// why it has none, the set the start carried is the guest's, and its owner is proved
// afterwards without a token, never minted one, each proof handing over the set alone.
func TestAStartWhoseGuestHoldsNoTokenRevokesItAndKeepsItsSecrets(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ctl, a, wire, clock, access := f.ctl, f.a, f.wire, f.clock, f.access

	wire.mu.Lock()
	wire.tokenUnheld = true
	wire.mu.Unlock()

	ws := runningWorkspace(t, ctl, a)

	started := wire.tokensSent(nodeapi.CommandWorkspaceLaunch)
	if len(started) != 1 || started[0] == "" {
		t.Fatalf("the start carried tokens %q, want one", started)
	}

	if launched := wire.setsSent(nodeapi.CommandWorkspaceLaunch); len(launched) != 1 || len(launched[0].Entries) != 2 {
		t.Fatalf("the start carried %v, want its set", launched)
	}

	if _, _, revoked := access.counts(); !slices.Contains(revoked, started[0]) {
		t.Error("the token a guest that holds none was started with was not revoked")
	}

	if back, err := a.Workspace(t.Context(), ws.ID); err != nil || back.TokenRefusal != "" {
		t.Fatalf("the ledger records %q, %v; want no refusal, which a controller before #1191 would read as one",
			back.TokenRefusal, err)
	}

	attempts, _, _ := access.counts()
	proofs, _, _ := access.proved()
	sets := len(wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	clock.advance(time.Hour)
	passes(t, ctl, 2)

	if again, _, _ := access.counts(); again != attempts {
		t.Errorf("%d mints asked for a guest that holds no token", again-attempts)
	}

	if n, _, _ := access.proved(); n <= proofs {
		t.Error("the owner of a guest that holds no token was never proved again")
	}

	sent := wire.setsSent(nodeapi.CommandWorkspaceDeliver)[sets:]
	if len(sent) != 1 || sent[0] == nil || len(sent[0].Entries) != 2 {
		t.Errorf("after its owner was proved the guest was sent %v, want its set alone", sent)
	}

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); slices.ContainsFunc(got,
		func(tok string) bool { return tok != "" }) {
		t.Errorf("a guest that holds no token was handed one: %q", got)
	}

	// AT NO POINT, ITS START'S PASS INCLUDED, IS ITS SET TAKEN AWAY: nobody refused its owner.
	if all := wire.setsSent(nodeapi.CommandWorkspaceDeliver); slices.ContainsFunc(all,
		func(s *nodeapi.SecretSet) bool { return s != nil && len(s.Entries) == 0 }) {
		t.Errorf("a guest whose owner nobody refused was sent the empty set: %v", all)
	}
}

// A SET NOT ANSWERED AFTER A PROOF WITHOUT A TOKEN IS PROVED AND SENT AGAIN ON THE BACKOFF
// (#1191), never left until the token's next cadence: a guest whose set did not arrive,
// one cleared after a refusal among them, gets it within minutes.
func TestASetNotAnsweredAfterAProofIsSentAgainOnTheBackoff(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ctl, a, wire, clock := f.ctl, f.a, f.wire, f.clock
	_ = runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver - 1}
	wire.deliverFails = true
	wire.mu.Unlock()

	clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, ctl, 1)

	// ONCE IN THE PASS THAT FAILED: the backoff, not the next renewal, asks again.
	sets := len(wire.setsSent(nodeapi.CommandWorkspaceDeliver))
	if n, _, _ := f.access.proved(); sets != 1 || n != 1 {
		t.Fatalf("the pass whose set was not answered sent %d sets and proved %d times, want 1 and 1", sets, n)
	}

	wire.mu.Lock()
	wire.deliverFails = false
	wire.mu.Unlock()

	clock.advance(10 * time.Minute)
	passes(t, ctl, 2)

	if sent := wire.setsSent(nodeapi.CommandWorkspaceDeliver)[sets:]; len(sent) != 1 || sent[0] == nil ||
		len(sent[0].Entries) != 2 {
		t.Errorf("ten minutes after a set was not answered the guest was sent %v, want its set again", sent)
	}
}

// A SET THAT FAILED BESIDE A TOKEN ITS GUEST CANNOT HOLD IS SENT AGAIN ON THE BACKOFF (#1191):
// the node answered the deliver failed and token-unsupported, so the token is revoked, and
// the owner is proved and the set sent alone within minutes, never only at the token's
// cadence counted from its mint.
func TestASetThatFailedBesideAnUnheldTokenIsSentAgainOnTheBackoff(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ctl, a, wire, clock := f.ctl, f.a, f.wire, f.clock
	ws := runningWorkspace(t, ctl, a)

	// THE NODE ANSWERS A MINUTE AFTER THE MINT: the token's cadence, counted from its mint,
	// would hold the set back for forty minutes.
	wire.mu.Lock()
	wire.tokenUnheld, wire.deliverFails = true, true
	wire.onAsk = func(kind nodeapi.CommandKind) {
		if kind == nodeapi.CommandWorkspaceDeliver {
			clock.advance(time.Minute)
		}
	}
	wire.mu.Unlock()

	before := len(wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, ctl, 1)

	wire.mu.Lock()
	wire.onAsk = nil
	wire.mu.Unlock()

	// ONE DELIVER IN THE PASS THAT FAILED: none asked again before its backoff.
	if got := len(wire.setsSent(nodeapi.CommandWorkspaceDeliver)) - before; got != 1 {
		t.Fatalf("the pass whose deliver failed beside an unheld token sent %d sets, want 1", got)
	}

	if back, err := a.Workspace(t.Context(), ws.ID); err != nil || back.TokenRefusal != "" {
		t.Fatalf("the ledger records %q, %v; want no refusal, which a controller before #1191 would read as one",
			back.TokenRefusal, err)
	}

	sets := len(wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	wire.mu.Lock()
	wire.deliverFails = false
	wire.mu.Unlock()

	clock.advance(10 * time.Minute)
	passes(t, ctl, 2)

	if sent := wire.setsSent(nodeapi.CommandWorkspaceDeliver)[sets:]; len(sent) != 1 || sent[0] == nil ||
		len(sent[0].Entries) != 2 {
		t.Errorf("ten minutes after a set failed beside an unheld token the guest was sent %v, want its set alone",
			sent)
	}

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); got[len(got)-1] != "" {
		t.Error("the set sent again carried a token to a guest that holds none")
	}
}

// A START WHOSE ANSWER WAS LOST, ITS NODE GONE BACK BELOW THE RECEIVER'S WIRE, STILL LOSES ITS
// SECRETS TO GITHUB'S REFUSAL (#1191): the plane sends it no start again, and it is not yet
// running, but its guest may hold what the start carried, so its owner is proved without a
// token and a refusal sends the empty set; a proof sends it nothing.
func TestALostStartOnANodeGoneBackBelowTheReceiversWireLosesItsSecretsToARefusal(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ctl, a, wire, clock, access := f.ctl, f.a, f.wire, f.clock, f.access

	wire.mu.Lock()
	wire.loseLaunch = true
	wire.mu.Unlock()

	g := publishedGoldenThrough(t, ctl, a)

	if _, err := ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "lost", GoldenID: g.ID, By: "test"}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, ctl, 1)

	if launched := wire.setsSent(nodeapi.CommandWorkspaceLaunch); len(launched) == 0 ||
		len(launched[len(launched)-1].Entries) != 2 {
		t.Fatalf("the start carried %v, want its set", launched)
	}

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver - 1}
	wire.mu.Unlock()

	// PROVED, ON THE TOKEN'S CADENCE FROM ITS START'S MINT: nothing is sent to a start not
	// known running.
	proofs, _, _ := access.proved()
	sets := len(wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, ctl, 1)

	if n, _, _ := access.proved(); n <= proofs {
		t.Fatal("the owner of a start a node below the receiver's wire may hold was never proved")
	}

	if got := len(wire.setsSent(nodeapi.CommandWorkspaceDeliver)); got != sets {
		t.Errorf("a proved owner's start not known running was sent %d sets", got-sets)
	}

	// ON THE TOKEN'S CADENCE, never again within it.
	proofs, _, _ = access.proved()

	clock.advance(10 * time.Minute)
	passes(t, ctl, 3)

	if n, _, _ := access.proved(); n != proofs {
		t.Errorf("within the token's cadence the owner of a start not known running was proved %d more times",
			n-proofs)
	}

	// REFUSED: the empty set, with no token.
	access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))
	clock.advance(time.Hour)
	passes(t, ctl, 1)

	sent := wire.setsSent(nodeapi.CommandWorkspaceDeliver)[sets:]
	if len(sent) == 0 || sent[len(sent)-1] == nil || len(sent[len(sent)-1].Entries) != 0 {
		t.Fatalf("a refused owner's start a node below the receiver's wire may hold was sent %v, want the empty set",
			sent)
	}

	if got := wire.tokensSent(nodeapi.CommandWorkspaceDeliver); slices.ContainsFunc(got,
		func(tok string) bool { return tok != "" }) {
		t.Errorf("a node below the receiver's wire was handed a token: %q", got)
	}
}

// A SET THAT CANNOT BE MADE WHEN THE OWNER IS PROVED WITHOUT A TOKEN IS PROVED AND MADE AGAIN
// ON THE BACKOFF (#1191): a key or ledger that did not answer is could-not-tell, never a set
// handed over, so the guest is not left until the token's next cadence.
func TestASetThatCannotBeMadeAfterAProofIsMadeAgainOnTheBackoff(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ctl, a, wire, clock, sets := f.ctl, f.a, f.wire, f.clock, f.sets
	_ = runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver - 1}
	wire.mu.Unlock()

	sets.set(nil, errors.New("the key service did not answer"))

	sent := len(wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, ctl, 1)

	if got := len(wire.setsSent(nodeapi.CommandWorkspaceDeliver)); got != sent {
		t.Fatalf("a set that could not be made was sent %d times", got-sent)
	}

	sets.set(twoSecrets(), nil)
	clock.advance(10 * time.Minute)
	passes(t, ctl, 2)

	if got := wire.setsSent(nodeapi.CommandWorkspaceDeliver)[sent:]; len(got) != 1 || got[0] == nil ||
		len(got[0].Entries) != 2 {
		t.Errorf("ten minutes after its set could not be made the guest was sent %v, want its set", got)
	}
}

// A NODE THAT KEEPS FAILING A SET AFTER EACH PROOF IS ASKED AT A GROWING PACE (#1191): the
// failures are reset only once a set is handed over, and the wait counts from the deliver's
// answer, so a stalled node never spends its own backoff on fresh proofs.
func TestANodeThatKeepsFailingASetIsAskedAtAGrowingPace(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ctl, a, wire, clock, access := f.ctl, f.a, f.wire, f.clock, f.access
	_ = runningWorkspace(t, ctl, a)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver - 1}
	wire.deliverFails = true
	wire.mu.Unlock()

	clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, ctl, 1)

	// THE FIRST FAILURE WAITS THIRTY SECONDS: asked again after them.
	first, _, _ := access.proved()

	clock.advance(31 * time.Second)
	passes(t, ctl, 1)

	second, _, _ := access.proved()
	if second != first+1 {
		t.Fatalf("thirty-one seconds after the first failure the owner was proved %d more times, want 1",
			second-first)
	}

	// THE SECOND WAITS A MINUTE: not asked again thirty-one seconds later.
	clock.advance(31 * time.Second)
	passes(t, ctl, 1)

	if third, _, _ := access.proved(); third != second {
		t.Errorf("thirty-one seconds after the second failure the owner was proved %d more times, want none",
			third-second)
	}
}

// A NODE'S TOKEN_UNSUPPORTED ON A START THAT CARRIED NO TOKEN CHANGES NOTHING (#1191): a
// refused owner's start carries the empty set alone, and a node that says its guest holds no
// token cannot clear GitHub's refusal, which the ledger keeps.
func TestTokenUnsupportedOnAStartWithoutATokenKeepsTheRefusal(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ctl, a, wire, access := f.ctl, f.a, f.wire, f.access

	access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))

	wire.mu.Lock()
	wire.tokenUnheldAlways = true
	wire.mu.Unlock()

	ws := runningWorkspace(t, ctl, a)

	if started := wire.tokensSent(nodeapi.CommandWorkspaceLaunch); len(started) != 1 || started[0] != "" {
		t.Fatalf("a refused owner's start carried tokens %q, want none", started)
	}

	if back, err := a.Workspace(t.Context(), ws.ID); err != nil || back.TokenRefusal != workspace.TokenNoWriteAccess {
		t.Errorf("after a node said a start without a token held none the ledger records %q, %v; want the refusal",
			back.TokenRefusal, err)
	}
}

// A SET THAT COULD NOT BE MADE BESIDE A TOKEN ITS GUEST CANNOT HOLD IS MADE AGAIN ON THE
// BACKOFF (#1191): the deliver carried the token alone and was answered done and
// token-unsupported, so the owner is proved and the set made within minutes, never only at
// the token's cadence counted from its mint.
func TestASetNotMadeBesideAnUnheldTokenIsMadeAgainOnTheBackoff(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	ctl, a, wire, clock, sets := f.ctl, f.a, f.wire, f.clock, f.sets
	_ = runningWorkspace(t, ctl, a)

	// THE NODE ANSWERS A MINUTE AFTER THE MINT: the token's cadence, counted from its mint,
	// would hold the set back for forty minutes.
	wire.mu.Lock()
	wire.tokenUnheld = true
	wire.onAsk = func(kind nodeapi.CommandKind) {
		if kind == nodeapi.CommandWorkspaceDeliver {
			clock.advance(time.Minute)
		}
	}
	wire.mu.Unlock()

	sets.set(nil, errors.New("the key service did not answer"))

	clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, ctl, 1)

	wire.mu.Lock()
	wire.onAsk = nil
	wire.mu.Unlock()

	sent := len(wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	sets.set(twoSecrets(), nil)
	clock.advance(10 * time.Minute)
	passes(t, ctl, 2)

	if got := wire.setsSent(nodeapi.CommandWorkspaceDeliver)[sent:]; len(got) != 1 || got[0] == nil ||
		len(got[0].Entries) != 2 {
		t.Errorf("ten minutes after a set could not be made beside an unheld token the guest was sent %v, want "+
			"its set", got)
	}
}

// lostStartBelowTheReceiversWire is a workspace whose start's answer was lost, its node gone
// back below the receiver's wire since, and its owner refused by GitHub, the empty set sent.
func lostStartBelowTheReceiversWire(t *testing.T, f secretsFixture) {
	t.Helper()

	f.wire.mu.Lock()
	f.wire.loseLaunch = true
	f.wire.mu.Unlock()

	g := publishedGoldenThrough(t, f.ctl, f.a)

	if _, err := f.ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "lost", GoldenID: g.ID, By: "test"}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, f.ctl, 1)

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver - 1}
	f.wire.mu.Unlock()

	sets := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	// ON THE TOKEN'S CADENCE FROM ITS START'S MINT, as a running guest's owner is proved.
	f.access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))
	f.clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 1)

	sent := f.wire.setsSent(nodeapi.CommandWorkspaceDeliver)[sets:]
	if len(sent) == 0 || sent[len(sent)-1] == nil || len(sent[len(sent)-1].Entries) != 0 {
		t.Fatalf("a refused owner's lost start was sent %v, want the empty set", sent)
	}
}

// A REFUSAL GITHUB NO LONGER CONFIRMS STARTS NOTHING (#1191): after a lost start's owner was
// refused below the receiver's wire, a proof GitHub does not answer leaves no refusal
// standing, so a node back at the wire is sent no start without a token until GitHub is
// asked again, as after a mint it did not answer.
func TestAnUnansweredProofLeavesNoRefusalToStartOn(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	lostStartBelowTheReceiversWire(t, f)

	f.access.set(errors.New("github: the installation's token could not be minted: timeout"))
	f.clock.advance(github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 1)

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver}
	f.wire.mu.Unlock()

	launches := f.wire.count(nodeapi.CommandWorkspaceLaunch)
	passes(t, f.ctl, 1)

	if got := f.wire.count(nodeapi.CommandWorkspaceLaunch); got != launches {
		t.Errorf("within the backoff of a proof GitHub did not answer, a start was sent %d times on a refusal "+
			"GitHub no longer confirms", got-launches)
	}
}

// A SUCCESSOR OWES A LOST START THE REMOVAL THE LEDGER RECORDS (#1191): its predecessor
// recorded GitHub's refusal and the removal was not answered; a successor that GitHub does not
// answer sends the empty set on the ledger's record, as it does for a running guest.
func TestASuccessorOwesALostStartTheRemovalTheLedgerRecords(t *testing.T) {
	t.Parallel()

	f := secretsController(t)

	f.wire.mu.Lock()
	f.wire.deliverFails = true
	f.wire.mu.Unlock()

	// THE PREDECESSOR'S REFUSAL, ITS REMOVAL NOT ANSWERED (lostStartBelowTheReceiversWire's
	// own check finds the empty set sent, answered or not).
	lostStartBelowTheReceiversWire(t, f)

	f.wire.mu.Lock()
	f.wire.deliverFails = false
	f.wire.mu.Unlock()

	f.access.set(errors.New("github: the installation's token could not be minted: timeout"))

	successor, err := workspacectl.New(f.a, f.wire, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, ctlDeployment, nil,
		workspacectl.WithInterval(time.Hour, time.Nanosecond), workspacectl.WithWriteAccess(f.access),
		workspacectl.WithClock(f.clock.now), workspacectl.WithSecrets(f.sets))
	if err != nil {
		t.Fatal(err)
	}

	sets := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	f.clock.advance(time.Minute)
	passes(t, successor, 1)

	sent := f.wire.setsSent(nodeapi.CommandWorkspaceDeliver)[sets:]
	if len(sent) == 0 || sent[len(sent)-1] == nil || len(sent[len(sent)-1].Entries) != 0 {
		t.Errorf("a successor GitHub did not answer sent a lost start's refused owner %v, want the empty set "+
			"the ledger owes", sent)
	}
}

// lostStart is a create whose start was sent, carrying its set, and whose answer was lost: a
// dispatched start (#1380).
func lostStart(t *testing.T, f secretsFixture) {
	t.Helper()

	f.wire.mu.Lock()
	f.wire.loseLaunch = true
	f.wire.mu.Unlock()

	g := publishedGoldenThrough(t, f.ctl, f.a)

	if _, err := f.ctl.Create(t.Context(), workspacectl.CreateRequest{Owner: "octocat", Organisation: "acme",
		Repository: "acme/web", Name: "dispatched", GoldenID: g.ID, By: "test"}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	passes(t, f.ctl, 1)

	if launched := f.wire.setsSent(nodeapi.CommandWorkspaceLaunch); len(launched) == 0 ||
		len(launched[len(launched)-1].Entries) != 2 {
		t.Fatalf("the start carried %v, want its set", launched)
	}
}

// emptySetsSince is how many delivers after the first sets carried the empty set; in that
// window of a refusal, none carries a set that is not empty, or a token.
func emptySetsSince(t *testing.T, w *scriptedWire, sets int) int {
	t.Helper()

	n := 0

	for _, s := range w.setsSent(nodeapi.CommandWorkspaceDeliver)[sets:] {
		switch {
		case s == nil:
		case len(s.Entries) == 0:
			n++
		default:
			t.Errorf("a refused owner's guest was handed a set: %s", names(s))
		}
	}

	if got := w.tokensSent(nodeapi.CommandWorkspaceDeliver)[sets:]; slices.ContainsFunc(got,
		func(tok string) bool { return tok != "" }) {
		t.Errorf("a refused owner's guest was handed a token: %q", got)
	}

	return n
}

// A DISPATCHED START'S OWED REMOVAL SURVIVES ITS NODE COMING BACK TO THE RECEIVER'S WIRE
// (#1380): its owner refused while its node was below 79, the removal not answered, and
// GitHub unavailable from then on, the removal is still sent at 79, where its start waits on
// a mint GitHub does not answer.
func TestADispatchedStartsOwedRemovalSurvivesItsNodesReturn(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	lostStart(t, f)

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver - 1}
	f.wire.deliverFails = true
	f.wire.mu.Unlock()

	f.access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))
	f.clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 1)

	// GITHUB GOES DOWN, AND A DUE PROOF IS ASKED AND NOT ANSWERED, the removal still failing:
	// nothing refuses the owner now, and only the debt says the removal is owed.
	f.access.set(errors.New("github: the installation's token could not be minted: timeout"))

	proofs, _, _ := f.access.proved()

	f.clock.advance(github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 1)

	if n, _, _ := f.access.proved(); n <= proofs {
		t.Fatal("no proof was asked while GitHub was down, so this stages nothing")
	}

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver}
	f.wire.deliverFails = false
	f.wire.mu.Unlock()

	sets := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))
	launches := f.wire.count(nodeapi.CommandWorkspaceLaunch)

	f.clock.advance(10 * time.Minute)
	passes(t, f.ctl, 2)

	if n := emptySetsSince(t, f.wire, sets); n == 0 {
		t.Error("a dispatched start's owed removal was not sent once its node came back to the receiver's wire")
	}

	if got := f.wire.count(nodeapi.CommandWorkspaceLaunch); got != launches {
		t.Errorf("a start GitHub did not prove was sent again %d times", got-launches)
	}
}

// A SUCCESSOR CARRIES A DISPATCHED START'S OWED REMOVAL AT THE RECEIVER'S WIRE (#1380): it
// reads the refusal from the ledger, GitHub does not answer it, and it sends the removal,
// though the start waits on a mint.
func TestASuccessorCarriesADispatchedStartsOwedRemovalAtTheReceiversWire(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	lostStart(t, f)

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver - 1}
	f.wire.deliverFails = true
	f.wire.mu.Unlock()

	f.access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))
	f.clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 1)

	f.access.set(errors.New("github: the installation's token could not be minted: timeout"))

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver}
	f.wire.deliverFails = false
	f.wire.mu.Unlock()

	successor := successorOf(t, f)
	sets := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	f.clock.advance(time.Minute)
	passes(t, successor, 2)

	if n := emptySetsSince(t, f.wire, sets); n == 0 {
		t.Error("a successor GitHub did not answer sent no removal the ledger owes a dispatched start")
	}
}

// A CONTROLLER THAT STARTED BETWEEN A START'S HAND-OFF AND ITS OWNER'S REFUSAL REMOVES WHAT
// THE START CARRIED (#1380): it knows nothing of what was sent, so it assumes a set was, and
// GitHub's refusal sends the removal by deliver, not only by a start sent again.
func TestARestartBetweenAHandOffAndARefusalStillRemovesTheSet(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	lostStart(t, f)

	successor := successorOf(t, f)

	f.access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))

	sets := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	f.clock.advance(time.Minute)
	passes(t, successor, 2)

	if n := emptySetsSince(t, f.wire, sets); n == 0 {
		t.Error("a controller that started after a start's hand-off sent no removal on its owner's refusal")
	}
}

// A REMOVAL THAT KEEPS FAILING NEVER SKIPS A DUE PROOF (#1380): GitHub proving the owner again
// is asked all the same, and cancels the removal. A pass runs the renewal twice, and the
// second finds the failed removal paced and passes over it, so this holds the proof is asked
// within the pass; that the first sweep asks it is held by reading proveWithoutToken, since a
// compute the rotation's allowance reaches once a pass has only that sweep.
func TestARemovalThatKeepsFailingNeverSkipsADueProof(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	_ = runningWorkspace(t, f.ctl, f.a)

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver - 1}
	f.wire.deliverFails = true
	f.wire.mu.Unlock()

	f.access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))
	f.clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 1)

	f.access.set(nil)

	proofs, _, _ := f.access.proved()

	f.clock.advance(github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 1)

	if n, _, _ := f.access.proved(); n <= proofs {
		t.Error("a removal that failed kept the due proof of its owner from being asked")
	}
}

// A PROOF ON A NODE THAT CANNOT CARRY A SET OWES THE SET (#1380): upgraded to the secrets'
// wire, the guest is handed it at the next pass, never only at the next proof.
func TestAProofOnANodeThatCannotCarryASetOwesIt(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	_ = runningWorkspace(t, f.ctl, f.a)

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspaceSecrets - 1}
	f.wire.mu.Unlock()

	proofs, _, _ := f.access.proved()
	sets := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	f.clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 1)

	// PROVED AT 66, AND SENT NOTHING THERE.
	if n, _, _ := f.access.proved(); n != proofs+1 || len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver)) != sets {
		t.Fatalf("at a node below the secrets' wire the owner was proved %d times and sent %d sets, want 1 and 0",
			n-proofs, len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))-sets)
	}

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspaceSecrets}
	f.wire.mu.Unlock()

	f.clock.advance(time.Minute)
	passes(t, f.ctl, 1)

	if got := f.wire.setsSent(nodeapi.CommandWorkspaceDeliver)[sets:]; len(got) != 1 || got[0] == nil ||
		len(got[0].Entries) != 2 {
		t.Errorf("a minute after its node could carry a set, a guest proved while it could not was sent %v", got)
	}
}

// A DISPATCHED START'S OWNER IS NOT ASKED AGAIN WITHIN ITS START'S MINT'S CADENCE (#1380):
// the start's mint is the proof the renewal reads. (A start still launching past its token's
// renewal point, or a successor's first pass, can ask twice in one pass: once in each path.)
func TestADispatchedStartsOwnerIsNotAskedAgainWithinItsMintsCadence(t *testing.T) {
	t.Parallel()

	f := secretsController(t)

	// FROM BEFORE THE START: its own pass's renewal reads the mint as the proof.
	proofs, _, _ := f.access.proved()
	attempts, _, _ := f.access.counts()

	lostStart(t, f)

	f.clock.advance(10 * time.Minute)
	passes(t, f.ctl, 3)

	if n, _, _ := f.access.proved(); n != proofs {
		t.Errorf("within the cadence of its start's mint, a dispatched start's owner was proved %d more times",
			n-proofs)
	}

	if n, _, _ := f.access.counts(); n != attempts+1 {
		t.Errorf("a dispatched start and its retries asked %d mints within its token's renewal point, want 1",
			n-attempts)
	}
}

// successorOf is a controller over f's ledger, wire, access and secrets that took over.
func successorOf(t *testing.T, f secretsFixture) *workspacectl.Controller {
	t.Helper()

	successor, err := workspacectl.New(f.a, f.wire, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, ctlDeployment, nil,
		workspacectl.WithInterval(time.Hour, time.Nanosecond), workspacectl.WithWriteAccess(f.access),
		workspacectl.WithClock(f.clock.now), workspacectl.WithSecrets(f.sets))
	if err != nil {
		t.Fatal(err)
	}

	return successor
}

// A REMOVAL HELD BY A NODE TOO OLD TO CARRY IT IS SENT AS SOON AS THE NODE CAN (#1380), never
// at the pace that said it was held.
func TestARemovalHeldByAnOldNodeIsSentOnceItCan(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	_ = runningWorkspace(t, f.ctl, f.a)

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspaceSecrets - 1}
	f.wire.mu.Unlock()

	f.access.set(fmt.Errorf("github: proved acme/web: %w", github.ErrNoWriteAccess))
	f.clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 1)

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspaceSecrets}
	f.wire.mu.Unlock()

	sets := len(f.wire.setsSent(nodeapi.CommandWorkspaceDeliver))

	f.clock.advance(time.Minute)
	passes(t, f.ctl, 1)

	if n := emptySetsSince(t, f.wire, sets); n == 0 {
		t.Error("a minute after its node could carry it, a removal held by an old node was not sent")
	}
}

// A SET DELIVERED BESIDE A TOKEN IS NO LONGER OWED (#1380): a guest proved while its node could
// carry no set, then handed its set with a renewed token, is not proved again at once when its
// node goes below the receiver's wire, the cadence counting from that token's mint.
func TestASetDeliveredBesideATokenIsNoLongerOwed(t *testing.T) {
	t.Parallel()

	f := secretsController(t)
	_ = runningWorkspace(t, f.ctl, f.a)

	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionWorkspaceSecrets - 1}
	f.wire.mu.Unlock()

	f.clock.advance(time.Hour - github.RepositoryTokenRenewal + time.Second)
	passes(t, f.ctl, 1)

	// AT THE RECEIVER'S WIRE: renewed, the set going with the token.
	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver}
	f.wire.mu.Unlock()

	tokens := len(f.wire.tokensSent(nodeapi.CommandWorkspaceDeliver))

	f.clock.advance(time.Minute)
	passes(t, f.ctl, 1)

	if got := f.wire.tokensSent(nodeapi.CommandWorkspaceDeliver)[tokens:]; len(got) == 0 || got[len(got)-1] == "" {
		t.Fatalf("at the receiver's wire the guest was handed %q, want its renewed token", got)
	}

	// BELOW IT AGAIN: no proof within the renewed token's cadence.
	f.wire.mu.Lock()
	f.wire.wires = map[string]int{ctlNode: nodeapi.VersionTokenReceiver - 1}
	f.wire.mu.Unlock()

	proofs, _, _ := f.access.proved()

	f.clock.advance(time.Minute)
	passes(t, f.ctl, 2)

	if n, _, _ := f.access.proved(); n != proofs {
		t.Errorf("a set delivered beside a token was still owed: the owner was proved %d more times at once",
			n-proofs)
	}
}

package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// cephPlace is where fakeCephHomes gives its keys unless a test moves it.
const cephPlace = "cephfs 3ca15a40-d93c-4e23-8289-ff75d0d39b85 homes/billet"

// fakeCephHomes makes a cephfs home with a key for every compute, as the control plane
// provisions one (#1157), and revokes keys as it is asked, recording each revocation.
// Its Home records whether the ledger held the compute's obligation when the key was
// made, which is the order the controller owes.
type fakeCephHomes struct {
	a *alloc.Allocator

	mu sync.Mutex
	// place is what Where answers, and given where Home's key says it was given ("" for
	// place); whereErr fails Where, and revokeErr every revocation.
	place, given string
	whereErr     error
	// renew is what RenewAfter answers: a key the control plane revokes is never renewed,
	// whatever it says.
	renew     time.Duration
	revokeErr error
	// made counts the keys made, and unowed those made with no obligation recorded.
	made, unowed int
	revoked      []string
	// owners are the owners each revocation named, in order; wheres counts the questions of
	// where the homes are, and movedAfterMade, when set, is what Where answers once a key
	// was made: a store that moved while the key was made.
	owners []nodeapi.HomeOwner
	// revokeFails fails the revocation of the computes it names.
	revokeFails    map[string]bool
	wheres         int
	movedAfterMade string
	// madeAs, when set, is the entity Home's key is made under instead of Entity's; renamed
	// makes Entity name every key otherwise than it was made, as a control plane whose names
	// changed would; revokeAsked counts the revocations asked, whatever they answered.
	madeAs      string
	renamed     bool
	revokeAsked int
}

var (
	_ workspacectl.Homes       = (*fakeCephHomes)(nil)
	_ workspacectl.HomeRevoker = (*fakeCephHomes)(nil)
)

func (*fakeCephHomes) Backend() string                                     { return config.HomesCephFS }
func (f *fakeCephHomes) RenewAfter() time.Duration                         { return f.renew }
func (*fakeCephHomes) Current(context.Context, nodeapi.HomeDelivery) error { return nil }

func (*fakeCephHomes) Probe(context.Context) (*nodeapi.HomeProbe, error) {
	return nil, nil
}

func (*fakeCephHomes) Named(_ context.Context, ws workspace.Workspace) (nodeapi.HomeDelivery, bool, error) {
	return nodeapi.HomeDelivery{Backend: config.HomesCephFS,
		Owner: nodeapi.HomeOwner{Org: ws.OrganisationID, User: ws.OwnerID}}, true, nil
}

func (f *fakeCephHomes) Home(ctx context.Context, ws workspace.Workspace, cmp workspace.Compute) (nodeapi.HomeDelivery,
	error,
) {
	homes, err := f.a.ComputeHomes(ctx, cmp.ID)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.made++

	place := f.place
	if f.given != "" {
		place = f.given
	}

	owed := false

	for i := range homes {
		owed = owed || (homes[i].Place == f.place && !homes[i].Revoked)
	}

	if err != nil || !owed {
		f.unowed++
	}

	fsid := strings.Fields(place)[1]

	entity := fakeEntity(cmp.ID)
	if f.madeAs != "" {
		entity = f.madeAs
	}

	return nodeapi.HomeDelivery{Backend: config.HomesCephFS,
		Owner: nodeapi.HomeOwner{Org: ws.OrganisationID, User: ws.OwnerID},
		Ceph: &nodeapi.CephHomeDelivery{FSID: fsid, Monitors: []string{"10.20.0.5:3300"}, FS: "homes",
			Path: "/volumes/billet/h1/x", Entity: entity,
			Key: nodeapi.NewCredential("AQBzZWNyZXR0aRAAMDEyMzQ1Njc4OWFiY2RlZg==")}}, nil
}

func (f *fakeCephHomes) Where(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.wheres++

	if f.movedAfterMade != "" && f.made > 0 {
		return f.movedAfterMade, f.whereErr
	}

	return f.place, f.whereErr
}

func (*fakeCephHomes) Given(home nodeapi.HomeDelivery) (string, error) {
	if home.Ceph == nil {
		return "", errors.New("no key")
	}

	return "cephfs " + home.Ceph.FSID + " homes/billet", nil
}

// fakeEntity is the name fakeCephHomes gives compute's key.
func fakeEntity(compute string) string { return "billet-home-homes-billet-h1-" + compute }

func (f *fakeCephHomes) Entity(_ nodeapi.HomeOwner, compute string) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.renamed {
		return fakeEntity(compute) + "-renamed"
	}

	return fakeEntity(compute)
}

func (f *fakeCephHomes) Revoke(_ context.Context, owner nodeapi.HomeOwner, compute, place, entity string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.revokeAsked++

	if entity != fakeEntity(compute) {
		return errors.New("a revocation named another key than its compute's")
	}

	if f.revokeErr != nil {
		return f.revokeErr
	}

	if f.revokeFails[compute] {
		return errors.New("this compute's key could not be revoked")
	}

	if owner.Org <= 0 || owner.User <= 0 {
		return errors.New("an owner that is not one")
	}

	f.revoked = append(f.revoked, compute+" "+place)
	f.owners = append(f.owners, owner)

	return nil
}

func (f *fakeCephHomes) revocations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.revoked...)
}

func (f *fakeCephHomes) set(change func(*fakeCephHomes)) {
	f.mu.Lock()
	defer f.mu.Unlock()

	change(f)
}

// cephHomesController is a controller whose homes are fakeCephHomes', over one node at
// this build's wire that attaches cephfs homes.
func cephHomesController(t *testing.T) (*workspacectl.Controller, *scriptedWire, *fakeCephHomes, *tokenClock,
	*alloc.Allocator,
) {
	t.Helper()

	clock := &tokenClock{t: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)}
	homes := &fakeCephHomes{place: cephPlace}

	ctl, a, wire, _, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
		workspacectl.WithClock(clock.now), workspacectl.WithHomes(homes))

	homes.a = a

	wire.mu.Lock()
	wire.homes = []string{config.HomesCephFS}
	wire.mu.Unlock()

	return ctl, wire, homes, clock, a
}

// keysOwed is every place compute's key is still owed its revocation.
func keysOwed(t *testing.T, a *alloc.Allocator, compute string) []string {
	t.Helper()

	homes, err := a.ComputeHomes(t.Context(), compute)
	if err != nil {
		t.Fatalf("ComputeHomes: %v", err)
	}

	var out []string

	for i := range homes {
		if h := &homes[i]; !h.Revoked {
			out = append(out, h.Place)
		}
	}

	return out
}

// A CEPHFS HOME'S KEY IS RECORDED OWED BEFORE IT IS MADE (#1214), and the start carries
// it; while its compute runs, no pass revokes it.
func TestACephFSKeyIsOwedBeforeItIsMadeAndKeptWhileItsComputeRuns(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, _, a := cephHomesController(t)
	ws := runningWorkspace(t, ctl, a)

	homes.mu.Lock()
	made, unowed := homes.made, homes.unowed
	homes.mu.Unlock()

	if made == 0 || unowed != 0 {
		t.Fatalf("%d keys made, %d of them before their obligation was recorded; want every one after", made, unowed)
	}

	sent := wire.homesSent(nodeapi.CommandWorkspaceLaunch)
	if len(sent) == 0 || sent[len(sent)-1].Ceph == nil || sent[len(sent)-1].Ceph.Key == nil {
		t.Fatalf("the launch carried %+v, want the cephfs home and its key", sent)
	}

	passes(t, ctl, 3)

	if got := homes.revocations(); len(got) != 0 {
		t.Fatalf("a running compute's key was revoked: %v", got)
	}

	if got := keysOwed(t, a, ws.CurrentCompute); len(got) != 1 || got[0] != cephPlace {
		t.Fatalf("the running compute's key is owed at %v, want %s", got, cephPlace)
	}
}

// A KEY WHOSE OBLIGATION CANNOT BE RECORDED IS NEVER MADE: a store that cannot say where
// it is holds the start, and nothing is delivered.
func TestNoKeyIsMadeWithoutItsObligation(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, _, a := cephHomesController(t)
	homes.set(func(f *fakeCephHomes) { f.whereErr = errors.New("the monitors did not answer") })

	ws := createdWorkspace(t, ctl, a, "unrecorded")
	passes(t, ctl, 3)

	homes.mu.Lock()
	made := homes.made
	homes.mu.Unlock()

	if made != 0 {
		t.Fatalf("%d keys were made with no obligation recorded", made)
	}

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
		t.Fatalf("%d launches were sent with no home", n)
	}

	got, err := a.Workspace(t.Context(), ws.ID)
	if err != nil || got.State != workspace.StateCreating {
		t.Fatalf("the workspace is %s (%v), want still creating", got.State, err)
	}
}

// A KEY WHOSE OBLIGATION THE LEDGER REFUSES IS NEVER MADE: the store said where it is, and
// the record failed, so nothing is asked of the store and nothing is delivered.
func TestNoKeyIsMadeWhenItsObligationIsRefused(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, _, a := cephHomesController(t)
	homes.set(func(f *fakeCephHomes) { f.place = " " })

	createdWorkspace(t, ctl, a, "refused-record")
	passes(t, ctl, 3)

	homes.mu.Lock()
	made, wheres := homes.made, homes.wheres
	homes.mu.Unlock()

	if wheres == 0 {
		t.Fatal("the start never asked where the key would be given, so this case proves nothing")
	}

	if made != 0 {
		t.Fatalf("%d keys were made whose obligation the ledger refused", made)
	}

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
		t.Fatalf("%d launches were sent with no home", n)
	}
}

// A KEY MADE WHILE THE STORE MOVED IS DELIVERED TO NO GUEST: the store answers elsewhere
// once the key is made, so whether it is the one recorded cannot be told; it stays owed.
func TestAKeyMadeWhileItsStoreMovedIsNotDelivered(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, _, a := cephHomesController(t)
	homes.set(func(f *fakeCephHomes) { f.movedAfterMade = "cephfs 0b7e5a40-d93c-4e23-8289-ff75d0d39b85 homes/billet" })

	ws := createdWorkspace(t, ctl, a, "moved-after")
	passes(t, ctl, 3)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
		t.Fatalf("%d launches were sent with a key whose store moved while it was made", n)
	}

	got, err := a.Workspace(t.Context(), ws.ID)
	if err != nil {
		t.Fatalf("Workspace: %v", err)
	}

	if owed := keysOwed(t, a, got.CurrentCompute); len(owed) != 1 || owed[0] != cephPlace {
		t.Fatalf("the key is owed at %v, want %s", owed, cephPlace)
	}
}

// A KEY MADE UNDER ANOTHER NAME THAN ITS OBLIGATION RECORDS IS NEVER DELIVERED: its
// revocation would prove the recorded name absent and leave this one live.
func TestAKeyMadeUnderAnotherNameIsNotDelivered(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, _, a := cephHomesController(t)
	homes.set(func(f *fakeCephHomes) { f.madeAs = "billet-home-homes-billet-h2-0123456789abcdef0123456789abcdef" })

	ws := createdWorkspace(t, ctl, a, "made-as")
	passes(t, ctl, 3)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
		t.Fatalf("%d launches were sent with a key made under a name its record does not give", n)
	}

	got, err := a.Workspace(t.Context(), ws.ID)
	if err != nil {
		t.Fatalf("Workspace: %v", err)
	}

	homesOf, err := a.ComputeHomes(t.Context(), got.CurrentCompute)
	if err != nil || len(homesOf) != 1 || homesOf[0].Entity != fakeEntity(got.CurrentCompute) || homesOf[0].Revoked {
		t.Fatalf("the compute's obligations are %+v, %v, want one owed under %s", homesOf, err,
			fakeEntity(got.CurrentCompute))
	}
}

// A KEY IS REVOKED IN THE PASS ITS COMPUTE IS PROVED GONE IN, the revocations running after
// the computes: never one pass late, and never before.
func TestAKeyIsRevokedInThePassItsComputeIsProvedGone(t *testing.T) {
	t.Parallel()

	ctl, _, homes, _, a := cephHomesController(t)
	ws := runningWorkspace(t, ctl, a)
	compute := ws.CurrentCompute

	if err := ctl.Request(t.Context(), ws.ID, workspace.RequestDestroy, "test"); err != nil {
		t.Fatalf("Request: %v", err)
	}

	for range 5 {
		passes(t, ctl, 1)

		c, err := a.WorkspaceCompute(t.Context(), compute)
		if err != nil {
			t.Fatalf("WorkspaceCompute: %v", err)
		}

		got := homes.revocations()

		if c.Phase.Charged() {
			if len(got) != 0 {
				t.Fatalf("revoked %v while the compute is %s", got, c.Phase)
			}

			continue
		}

		if len(got) != 1 {
			t.Fatalf("the pass that proved the compute gone revoked %v, want its key", got)
		}

		return
	}

	t.Fatal("the destroy never proved the compute gone")
}

// A KEY GIVEN SOMEWHERE OTHER THAN ITS OBLIGATION SAYS IS OWED THERE TOO, AND DELIVERED TO
// NO GUEST: the store moved while it was made.
func TestAKeyGivenElsewhereIsOwedThereAndNeverDelivered(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, _, a := cephHomesController(t)
	elsewhere := "cephfs 0b7e5a40-d93c-4e23-8289-ff75d0d39b85 homes/billet"
	homes.set(func(f *fakeCephHomes) { f.given = elsewhere })

	ws := createdWorkspace(t, ctl, a, "moved")
	passes(t, ctl, 3)

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
		t.Fatalf("%d launches were sent with a key given elsewhere", n)
	}

	got, err := a.Workspace(t.Context(), ws.ID)
	if err != nil {
		t.Fatalf("Workspace: %v", err)
	}

	if owed := keysOwed(t, a, got.CurrentCompute); len(owed) != 2 {
		t.Fatalf("the key is owed at %v, want both its recorded place and %s", owed, elsewhere)
	}
}

// A KEY IS REVOKED ONLY ONCE ITS COMPUTE IS PROVED GONE, AND THEN WHATEVER ITS NODE DID
// (#1214, #1215): never while it runs, and after each proof a compute can end on.
func TestAKeyIsRevokedOnItsComputesProofWhateverItsNode(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		end  func(t *testing.T, ctl *workspacectl.Controller, wire *scriptedWire, clock *tokenClock,
			a *alloc.Allocator, ws workspace.Workspace)
	}{
		{"a destroy answered by a process that lists no homes", func(t *testing.T, ctl *workspacectl.Controller,
			wire *scriptedWire, _ *tokenClock, _ *alloc.Allocator, ws workspace.Workspace,
		) {
			t.Helper()

			wire.mu.Lock()
			wire.homes = nil
			wire.mu.Unlock()

			requestAndPass(t, ctl, ws, workspace.RequestDestroy)
		}},
		{"a destroy answered by a process at the first homes' wire", func(t *testing.T,
			ctl *workspacectl.Controller, wire *scriptedWire, _ *tokenClock, _ *alloc.Allocator,
			ws workspace.Workspace,
		) {
			t.Helper()

			wire.mu.Lock()
			wire.wires = map[string]int{ctlNode: nodeapi.VersionHomes}
			wire.mu.Unlock()

			requestAndPass(t, ctl, ws, workspace.RequestDestroy)
		}},
		{"two absences across the grace", func(t *testing.T, ctl *workspacectl.Controller, wire *scriptedWire,
			clock *tokenClock, a *alloc.Allocator, ws workspace.Workspace,
		) {
			t.Helper()

			wire.mu.Lock()
			wire.found = false
			wire.mu.Unlock()

			for range 4 {
				clock.advance(2 * time.Minute)
				passes(t, ctl, 1)
			}

			// A VMM THAT ENDED BY ITSELF SETTLED NOTHING (#1316): its home is recorded so.
			if got := workspaceRow(t, a, ws.ID).HomeUnsettled; got != nodeapi.HomeUnanswered {
				t.Fatalf("a VMM proved gone by its absence left its home recorded %q, want unanswered", got)
			}
		}},
		{"an operator's assertion for a decommissioned host", func(t *testing.T, ctl *workspacectl.Controller,
			_ *scriptedWire, _ *tokenClock, a *alloc.Allocator, ws workspace.Workspace,
		) {
			t.Helper()

			if _, err := a.Decommission(t.Context(), alloc.DecommissionRequest{Node: ctlNode, Actor: "ops",
				Force: true}); err != nil {
				t.Fatalf("Decommission: %v", err)
			}

			c, err := a.WorkspaceCompute(t.Context(), ws.CurrentCompute)
			if err != nil {
				t.Fatalf("WorkspaceCompute: %v", err)
			}

			if err := a.MarkComputeGone(t.Context(), c.ID, c.Epoch, workspace.ProofOperatorForced, "ops"); err != nil {
				t.Fatalf("MarkComputeGone: %v", err)
			}

			passes(t, ctl, 1)
		}},
		{"a suspend", func(t *testing.T, ctl *workspacectl.Controller, _ *scriptedWire, _ *tokenClock,
			a *alloc.Allocator, ws workspace.Workspace,
		) {
			t.Helper()

			sealable(t, a)

			requestAndPass(t, ctl, ws, workspace.RequestSuspend)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctl, wire, homes, clock, a := cephHomesController(t)

			wire.mu.Lock()
			wire.found, wire.running = true, true
			wire.mu.Unlock()

			ws := runningWorkspace(t, ctl, a)
			compute := ws.CurrentCompute

			passes(t, ctl, 2)

			if got := homes.revocations(); len(got) != 0 {
				t.Fatalf("a running compute's key was revoked before its proof: %v", got)
			}

			tc.end(t, ctl, wire, clock, a, ws)

			c, err := a.WorkspaceCompute(t.Context(), compute)
			if err != nil || c.Phase.Charged() {
				t.Fatalf("the compute is %s (%v), want it proved gone", c.Phase, err)
			}

			if got := homes.revocations(); len(got) != 1 || got[0] != compute+" "+cephPlace {
				t.Fatalf("revoked %v, want %s's key at %s once", got, compute, cephPlace)
			}

			// THE OWNER IT WAS GIVEN FOR, by GitHub's ids, whose subvolume names the key.
			homes.mu.Lock()
			owners := append([]nodeapi.HomeOwner(nil), homes.owners...)
			homes.mu.Unlock()

			if want := (nodeapi.HomeOwner{Org: provedOctocat.Organisation, User: provedOctocat.User}); len(owners) != 1 ||
				owners[0] != want {
				t.Fatalf("the revocation named owners %+v, want %+v", owners, want)
			}

			if owed := keysOwed(t, a, compute); len(owed) != 0 {
				t.Fatalf("the key is still owed at %v after its revocation", owed)
			}

			passes(t, ctl, 2)

			if got := homes.revocations(); len(got) != 1 {
				t.Fatalf("a revoked key was revoked again: %v", got)
			}
		})
	}
}

// A START THAT PROVED NOTHING BEGAN HAS ITS KEY REVOKED TOO: the key was made before the
// start was asked.
func TestARefusedStartsKeyIsRevoked(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, _, a := cephHomesController(t)

	wire.mu.Lock()
	wire.goldenAbsent = true
	wire.mu.Unlock()

	ws := createdWorkspace(t, ctl, a, "refused")
	passes(t, ctl, 3)

	computes, err := a.WorkspaceComputesOf(t.Context(), ws.ID)
	if err != nil || len(computes) == 0 {
		t.Fatalf("WorkspaceComputesOf: %+v, %v", computes, err)
	}

	first := computes[0]
	if first.Phase != workspace.PhaseRefused {
		t.Fatalf("the start's compute is %s, want refused", first.Phase)
	}

	got := homes.revocations()
	if len(got) == 0 || got[0] != first.ID+" "+cephPlace {
		t.Fatalf("revoked %v, want the refused start's key", got)
	}
}

// A REVOCATION THAT FAILS LEAVES THE KEY OWED AND IS ASKED AGAIN AFTER ITS BACKOFF; and a
// control plane that provisions no cephfs home says each pass that keys are owed.
func TestAFailedRevocationIsAskedAgainAndAnUnrevokableOneIsSaid(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, clock, a := cephHomesController(t)
	ws := runningWorkspace(t, ctl, a)
	compute := ws.CurrentCompute

	homes.set(func(f *fakeCephHomes) { f.revokeErr = errors.New("the volumes module did not answer") })
	requestAndPass(t, ctl, ws, workspace.RequestDestroy)

	// PROVED GONE, so what is owed is owed for the failure and not for want of a proof.
	if c, err := a.WorkspaceCompute(t.Context(), compute); err != nil || c.Phase.Charged() {
		t.Fatalf("the compute is %s (%v), want it proved gone", c.Phase, err)
	}

	if owed := keysOwed(t, a, compute); len(owed) != 1 {
		t.Fatalf("a failed revocation left %v owed, want its place", owed)
	}

	// A CONTROL PLANE WITH NO CEPHFS HOMES CANNOT REVOKE THE KEY, and says so every pass
	// rather than forget it.
	bare, err := workspacectl.New(a, wire, &config.WorkspacesConfig{GoldenImages: []string{"img"}}, ctlDeployment,
		nil, workspacectl.WithClock(clock.now))
	if err != nil {
		t.Fatalf("workspacectl.New: %v", err)
	}

	if err := bare.Pass(t.Context()); err == nil || !strings.Contains(err.Error(), "1 home keys of computes proved "+
		"gone are owed their revocation") {
		t.Fatalf("a control plane with no cephfs homes passed with %v, want it to say the key is owed", err)
	}

	if owed := keysOwed(t, a, compute); len(owed) != 1 {
		t.Fatalf("a control plane with no cephfs homes left %v owed, want the key still owed", owed)
	}

	homes.set(func(f *fakeCephHomes) { f.revokeErr = nil })
	passes(t, ctl, 1)

	if got := homes.revocations(); len(got) != 0 {
		t.Fatalf("a failed revocation was asked again before its backoff: %v", got)
	}

	clock.advance(time.Minute)
	passes(t, ctl, 1)

	if got := homes.revocations(); len(got) != 1 {
		t.Fatalf("after its backoff, revoked %v, want the key once", got)
	}

	if owed := keysOwed(t, a, compute); len(owed) != 0 {
		t.Fatalf("a revoked key is still owed at %v", owed)
	}
}

// A STORE THAT CANNOT SAY WHERE IT IS REVOKES NOTHING THAT PASS, AND A KEY GIVEN WHERE THE
// HOMES ARE NOT NOW IS HELD OWED, never asked of the store; once it can say, and the homes
// are where the key was given, the key is revoked.
func TestARevocationWaitsForTheStoreToSayWhereItIs(t *testing.T) {
	t.Parallel()

	ctl, _, homes, _, a := cephHomesController(t)
	ws := runningWorkspace(t, ctl, a)
	compute := ws.CurrentCompute

	homes.set(func(f *fakeCephHomes) { f.whereErr = errors.New("the monitors did not answer") })
	requestAndPass(t, ctl, ws, workspace.RequestDestroy)

	if c, err := a.WorkspaceCompute(t.Context(), compute); err != nil || c.Phase.Charged() {
		t.Fatalf("the compute is %s (%v), want it proved gone", c.Phase, err)
	}

	if got := homes.revocations(); len(got) != 0 {
		t.Fatalf("a store that could not say where it is was asked to revoke %v", got)
	}

	err := ctl.Pass(t.Context())
	if err == nil || !strings.Contains(err.Error(), "could not be told, so none is revoked this pass") {
		t.Fatalf("a pass whose store could not say where it is answered %v", err)
	}

	// THE HOMES ARE ELSEWHERE NOW: held, and the store asked nothing.
	homes.set(func(f *fakeCephHomes) {
		f.whereErr = nil
		f.place = "cephfs 0b7e5a40-d93c-4e23-8289-ff75d0d39b85 homes/billet"
	})

	err = ctl.Pass(t.Context())
	if err == nil || !strings.Contains(err.Error(), "1 home keys of computes proved gone are owed their revocation "+
		"at a place other than") {
		t.Fatalf("a pass whose homes moved answered %v, want the key held and said", err)
	}

	if got := homes.revocations(); len(got) != 0 {
		t.Fatalf("a key given elsewhere was revoked here: %v", got)
	}

	// THE HOMES ARE BACK, AND THIS CONTROL PLANE NAMES THE KEY OTHERWISE NOW: held the same
	// way, and the store asked nothing, since an absence proved of another name says nothing.
	homes.set(func(f *fakeCephHomes) { f.place, f.renamed = cephPlace, true })

	err = ctl.Pass(t.Context())
	if err == nil || !strings.Contains(err.Error(), "or under a name it would not give them now") {
		t.Fatalf("a pass that names the key otherwise answered %v, want the key held and said", err)
	}

	homes.set(func(f *fakeCephHomes) {
		if f.revokeAsked != 0 {
			t.Errorf("a key named otherwise was asked of the store %d times", f.revokeAsked)
		}

		f.renamed = false
	})
	passes(t, ctl, 1)

	if got := homes.revocations(); len(got) != 1 || got[0] != compute+" "+cephPlace {
		t.Fatalf("revoked %v once the homes are where the key was given, want it once", got)
	}
}

// A KEY THE CONTROL PLANE REVOKES IS MADE ONLY BY A START, after its obligation: whatever its
// renewal period says, a running workspace's home is never made again by a renewal.
func TestARevocableKeyIsNeverMadeByARenewal(t *testing.T) {
	t.Parallel()

	clock := &tokenClock{t: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)}
	homes := &fakeCephHomes{place: cephPlace, renew: time.Minute}

	ctl, a, wire, _, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
		workspacectl.WithClock(clock.now), workspacectl.WithHomes(homes))

	homes.a = a

	wire.mu.Lock()
	wire.homes = []string{config.HomesCephFS}
	wire.mu.Unlock()

	runningWorkspace(t, ctl, a)

	homes.mu.Lock()
	made := homes.made
	homes.mu.Unlock()

	for range 3 {
		clock.advance(5 * time.Minute)
		passes(t, ctl, 1)
	}

	homes.mu.Lock()
	again := homes.made
	homes.mu.Unlock()

	if again != made {
		t.Fatalf("%d keys were made after the start's %d, by renewals no obligation names", again-made, made)
	}

	if n := wire.count(nodeapi.CommandWorkspaceDeliver); n != 0 {
		t.Fatalf("%d delivers were sent to a workspace whose home never lapses", n)
	}
}

// KEYS THAT KEEP FAILING NEVER STARVE THE ONES AFTER THEM: a pass that stops at its failures'
// bound starts the next where it stopped, so a key whose store answers is revoked though
// the keys owed before it fail every pass.
func TestFailingKeysNeverStarveTheRevocationsAfterThem(t *testing.T) {
	t.Parallel()

	ctl, _, homes, clock, a := cephHomesController(t)

	var computes []string

	for _, name := range []string{"one", "two", "three", "four"} {
		ws := createdWorkspace(t, ctl, a, name)
		passes(t, ctl, 3)

		got, err := a.Workspace(t.Context(), ws.ID)
		if err != nil || got.State != workspace.StateRunning {
			t.Fatalf("workspace %s is %s (%v), want running", name, got.State, err)
		}

		computes = append(computes, got.CurrentCompute)
	}

	// EVERY KEY OWED, its compute proved gone, while the store answers nothing.
	homes.set(func(f *fakeCephHomes) { f.revokeErr = errors.New("the volumes module did not answer") })

	for _, c := range computes {
		cmp, err := a.WorkspaceCompute(t.Context(), c)
		if err != nil {
			t.Fatalf("WorkspaceCompute: %v", err)
		}

		if err := ctl.Request(t.Context(), cmp.WorkspaceID, workspace.RequestDestroy, "test"); err != nil {
			t.Fatalf("Request: %v", err)
		}
	}

	passes(t, ctl, 3)

	// THE FIRST THREE OWED FAIL FOR GOOD; THE FOURTH'S STORE ANSWERS. Each pass comes after
	// every backoff, so the first three are asked again every time.
	homes.set(func(f *fakeCephHomes) {
		f.revokeErr = nil
		f.revokeFails = map[string]bool{computes[0]: true, computes[1]: true, computes[2]: true}
	})

	for range 3 {
		clock.advance(10 * time.Minute)
		passes(t, ctl, 1)
	}

	if got := homes.revocations(); len(got) != 1 || got[0] != computes[3]+" "+cephPlace {
		t.Fatalf("revoked %v, want the fourth key, which the three failing before it never starve", got)
	}
}

// NO KEY IS MADE FOR A NODE BELOW THE WIRE THAT CARRIES IT (#1157): its start could never be
// sent there, so a node a version behind that still says it attaches cephfs (a registration
// that kept a newer process's list) makes the start wait, holding no key.
func TestNoKeyIsMadeForANodeBelowItsWire(t *testing.T) {
	t.Parallel()

	ctl, wire, homes, _, a := cephHomesController(t)

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionPlaneHomes - 1}
	wire.mu.Unlock()

	createdWorkspace(t, ctl, a, "behind")
	passes(t, ctl, 3)

	homes.mu.Lock()
	made := homes.made
	homes.mu.Unlock()

	if made != 0 {
		t.Fatalf("%d keys were made for a node a version behind the wire that carries them", made)
	}

	if n := wire.count(nodeapi.CommandWorkspaceLaunch); n != 0 {
		t.Fatalf("%d launches were sent", n)
	}
}

// requestAndPass asks kind of ws and carries it out.
func requestAndPass(t *testing.T, ctl *workspacectl.Controller, ws workspace.Workspace, kind workspace.Request) {
	t.Helper()

	if err := ctl.Request(t.Context(), ws.ID, kind, "test"); err != nil {
		t.Fatalf("Request %s: %v", kind, err)
	}

	passes(t, ctl, 3)
}

// A CEPHFS HOME'S CONVERSATION IS KEPT IN THE VOLUME AND GROUP ITS KEY WAS MADE IN (#1037,
// #1157): a start that carried a key on the volume the deployment's homes name records its
// conversation kept in `cephfs:<fs>/<group>`, which the deployment's homes name as long as
// they are the same; one whose key names another volume records the backend alone, which
// no configured home names, so that conversation is never resumed.
func TestACephFSConversationIsKeptInItsVolumeAndGroup(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		fs, want string
	}{
		"its own volume": {"homes", "cephfs:homes/billet"},
		"another volume": {"other", config.HomesCephFS},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			homes := &fakeCephHomes{place: cephPlace}
			ctl, a, wire, _, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img"},
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}},
				Homes: &config.HomesConfig{Backend: config.HomesCephFS,
					CephFS: &config.CephFSHomesConfig{FS: tc.fs, Group: "billet"}}},
				workspacectl.WithHomes(homes))

			homes.a = a

			wire.mu.Lock()
			wire.homes = []string{config.HomesCephFS}
			wire.mu.Unlock()

			ws := createdWorkspace(t, ctl, a, "kept")
			passes(t, ctl, 2)

			if n := wire.count(nodeapi.CommandWorkspaceLaunch); n == 0 {
				t.Fatal("the workspace was never started")
			}

			if got := workspaceRow(t, a, ws.ID).ConversationHome; got != tc.want {
				t.Fatalf("the conversation is kept in %q, want %q", got, tc.want)
			}
		})
	}
}

// A PASS RESUMES AT THE KEY THE LAST ONE STOPPED AT, by that key, not by where it stood: a
// key revoked before it shifts the list, and the key whose turn it was still comes first.
func TestARevocationPassResumesAtTheKeyTheLastStoppedAt(t *testing.T) {
	t.Parallel()

	ctl, _, homes, clock, a := cephHomesController(t)

	var computes []string

	for _, name := range []string{"one", "two", "three", "four", "five", "six"} {
		ws := createdWorkspace(t, ctl, a, name)
		passes(t, ctl, 3)

		got, err := a.Workspace(t.Context(), ws.ID)
		if err != nil || got.State != workspace.StateRunning {
			t.Fatalf("workspace %s is %s (%v), want running", name, got.State, err)
		}

		computes = append(computes, got.CurrentCompute)
	}

	// EVERY COMPUTE PROVED GONE WHILE THE STORE CANNOT SAY WHERE IT IS, so no pass revokes
	// anything before all six are owed; the second to fourth then fail for good, so a pass
	// revokes the first and stops at the fifth.
	homes.set(func(f *fakeCephHomes) { f.whereErr = errors.New("the monitors did not answer") })

	for _, c := range computes {
		cmp, err := a.WorkspaceCompute(t.Context(), c)
		if err != nil {
			t.Fatalf("WorkspaceCompute: %v", err)
		}

		if err := ctl.Request(t.Context(), cmp.WorkspaceID, workspace.RequestDestroy, "test"); err != nil {
			t.Fatalf("Request: %v", err)
		}
	}

	passes(t, ctl, 5)

	for _, c := range computes {
		if cmp, err := a.WorkspaceCompute(t.Context(), c); err != nil || cmp.Phase.Charged() {
			t.Fatalf("compute %s is %s (%v), want proved gone", c, cmp.Phase, err)
		}
	}

	homes.set(func(f *fakeCephHomes) {
		f.whereErr = nil
		f.revokeFails = map[string]bool{computes[1]: true, computes[2]: true, computes[3]: true}
	})

	passes(t, ctl, 1)

	if got := homes.revocations(); len(got) != 1 || got[0] != computes[0]+" "+cephPlace {
		t.Fatalf("the first pass revoked %v, want the first key alone before three failures stopped it", got)
	}

	// PAST EVERY BACKOFF: the fifth comes first, then the sixth, and the failing three stop
	// the pass again only after them.
	clock.advance(10 * time.Minute)
	passes(t, ctl, 1)

	want := []string{computes[0] + " " + cephPlace, computes[4] + " " + cephPlace, computes[5] + " " + cephPlace}
	if got := homes.revocations(); !slices.Equal(got, want) {
		t.Fatalf("the passes revoked %v, want %v: the key whose turn it was first", got, want)
	}
}

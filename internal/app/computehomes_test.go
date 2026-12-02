package app

import (
	"context"
	"errors"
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
	revokeErr    error
	// made counts the keys made, and unowed those made with no obligation recorded.
	made, unowed int
	revoked      []string
}

var (
	_ workspacectl.Homes       = (*fakeCephHomes)(nil)
	_ workspacectl.HomeRevoker = (*fakeCephHomes)(nil)
)

func (*fakeCephHomes) Backend() string                                     { return config.HomesCephFS }
func (*fakeCephHomes) RenewAfter() time.Duration                           { return 0 }
func (*fakeCephHomes) Current(context.Context, nodeapi.HomeDelivery) error { return nil }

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

	for _, h := range homes {
		owed = owed || (h.Place == f.place && !h.Revoked)
	}

	if err != nil || !owed {
		f.unowed++
	}

	fsid := strings.Fields(place)[1]

	return nodeapi.HomeDelivery{Backend: config.HomesCephFS,
		Owner: nodeapi.HomeOwner{Org: ws.OrganisationID, User: ws.OwnerID},
		Ceph: &nodeapi.CephHomeDelivery{FSID: fsid, Monitors: []string{"10.20.0.5:3300"}, FS: "homes",
			Path: "/volumes/billet/h1/x", Entity: "billet-home-homes-billet-h1-" + cmp.ID,
			Key: nodeapi.NewCredential("AQBzZWNyZXR0aRAAMDEyMzQ1Njc4OWFiY2RlZg==")}}, nil
}

func (f *fakeCephHomes) Where(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.place, f.whereErr
}

func (*fakeCephHomes) Given(home nodeapi.HomeDelivery) (string, error) {
	if home.Ceph == nil {
		return "", errors.New("no key")
	}

	return "cephfs " + home.Ceph.FSID + " homes/billet", nil
}

func (f *fakeCephHomes) Revoke(_ context.Context, owner nodeapi.HomeOwner, compute, place string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.revokeErr != nil {
		return f.revokeErr
	}

	if owner.Org <= 0 || owner.User <= 0 {
		return errors.New("an owner that is not one")
	}

	f.revoked = append(f.revoked, compute+" "+place)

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

	for _, h := range homes {
		if !h.Revoked {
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
			clock *tokenClock, _ *alloc.Allocator, _ workspace.Workspace,
		) {
			t.Helper()

			wire.mu.Lock()
			wire.found = false
			wire.mu.Unlock()

			for range 4 {
				clock.advance(2 * time.Minute)
				passes(t, ctl, 1)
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
			_ *alloc.Allocator, ws workspace.Workspace,
		) {
			t.Helper()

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

// requestAndPass asks kind of ws and carries it out.
func requestAndPass(t *testing.T, ctl *workspacectl.Controller, ws workspace.Workspace, kind workspace.Request) {
	t.Helper()

	if err := ctl.Request(t.Context(), ws.ID, kind, "test"); err != nil {
		t.Fatalf("Request %s: %v", kind, err)
	}

	passes(t, ctl, 3)
}

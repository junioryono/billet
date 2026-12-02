package rollout

import (
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgerdb"
	"github.com/junioryono/billet/internal/upgradeclaim"
)

// cordoned is the claim a host keeps after a rollback that could not be proved:
// the transaction's link, its journal at rolled_back with the failure recorded.
var cordoned = upgradeclaim.Claim{
	State: upgradeclaim.StateHeld, Kind: upgradeclaim.KindHostUpgrade,
	Dir: "/var/lib/billet/upgrades/upgrade-20261202T092212Z", Step: "rolled_back",
	Failure: "starting billet-node.service: the unit did not stay up", RolloutID: "fbe0c4e715279bb6",
	FromVersion: "v0.53.0", ToVersion: "v0.54.0",
}

// keepClaim writes the claim a host's node reported under epoch, as the plane
// does through the allocator, and fails the test unless the fence matched.
func keepClaim(t *testing.T, db *state.DB, name string, epoch int64, claim upgradeclaim.Claim) {
	t.Helper()

	encoded, err := upgradeclaim.Encode(claim)
	if err != nil {
		t.Fatalf("encode the claim: %v", err)
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		n, err := state.WriteQueries(tx).RecordNodeUpgradeClaim(t.Context(), ledgerdb.RecordNodeUpgradeClaimParams{
			UpgradeClaim: encoded, Name: name, Epoch: epoch,
		})
		if err == nil && n != 1 {
			err = errors.New("the epoch fence matched no row")
		}

		return err
	}); err != nil {
		t.Fatalf("keep %s's claim at epoch %d: %v", name, epoch, err)
	}
}

// rolledBack starts a rollout naming node and records it rolled back, the phase a
// cordoned transaction's host is shown in.
func rolledBack(t *testing.T, s *Store, node string) *Rollout {
	t.Helper()

	r, err := s.Start(t.Context(), StartRequest{
		TargetVersion: targetVersion, TargetDigest: targetDigest, PriorVersion: "v0.3.26",
		Policy: DefaultPolicy(), CreatedBy: "ops", Nodes: []string{node},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	for _, to := range []Phase{PhaseDraining, PhaseRollingBack, PhaseRolledBack} {
		if err := s.Advance(t.Context(), AdvanceRequest{RolloutID: r.ID, Node: node, To: to}); err != nil {
			t.Fatalf("advance to %s: %v", to, err)
		}
	}

	return r
}

// A RETRY THE HOST WOULD REFUSE IS REFUSED HERE (#1256), naming what keeps the
// claim and the commands that clear it, and the host stays rolled back; once the
// host registers again, a report its earlier registration made refuses nothing.
func TestARetryAHostWouldRefuseIsRefusedHere(t *testing.T) {
	db, s := open(t)
	r := rolledBack(t, s, "epyc-1")

	epoch := registerNode(t, db, "epyc-1", "v0.3.26", "inc-1")
	keepClaim(t, db, "epyc-1", epoch, cordoned)

	err := s.Advance(t.Context(), AdvanceRequest{RolloutID: r.ID, Node: "epyc-1", To: PhasePending,
		RefuseKeptClaim: true})
	if !errors.Is(err, ErrClaimKept) {
		t.Fatalf("a retry of a host that keeps its claim answered %v, want ErrClaimKept", err)
	}

	for _, says := range []string{"at step rolled_back", "rollout fbe0c4e715279bb6",
		"`billet host-upgrade --resume`", "`billet rollout retry epyc-1`"} {
		if !strings.Contains(err.Error(), says) {
			t.Errorf("the refusal does not say %q: %v", says, err)
		}
	}

	if got := phaseOf(t, s, r); got != PhaseRolledBack {
		t.Fatalf("a refused retry moved the host to %s", got)
	}

	// ONCE THE HOST REGISTERS AGAIN, the claim its earlier registration reported
	// is unknown, and refuses nothing.
	registerNode(t, db, "epyc-1", "v0.3.26", "inc-2")

	if err := s.Advance(t.Context(), AdvanceRequest{RolloutID: r.ID, Node: "epyc-1", To: PhasePending,
		RefuseKeptClaim: true}); err != nil {
		t.Fatalf("a claim an earlier registration reported refused a retry: %v", err)
	}
}

// A HOST WHOSE NODE REPORTS NO CLAIM, OR NOTHING AT ALL, OR A CLAIM IT COULD NOT
// READ, IS RETRIED: the host still refuses for itself, as it always has; and so
// is one whose claim the host or its converge releases by itself.
func TestARetryIsRefusedOnlyForAClaimReportedHeld(t *testing.T) {
	for _, tc := range []struct {
		name  string
		claim *upgradeclaim.Claim
	}{
		{"never reported", nil},
		{"none", &upgradeclaim.Claim{State: upgradeclaim.StateNone}},
		{"unreadable", &upgradeclaim.Claim{State: upgradeclaim.StateUnreadable, Reason: "permission denied"}},
		{"a converge's guard", &upgradeclaim.Claim{State: upgradeclaim.StateHeld, Kind: upgradeclaim.KindConvergeGuard}},
		{"a transaction that never staged", &upgradeclaim.Claim{State: upgradeclaim.StateHeld,
			Kind: upgradeclaim.KindHostUpgrade, Step: "claimed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, s := open(t)
			r := rolledBack(t, s, "epyc-2")

			epoch := registerNode(t, db, "epyc-2", "v0.3.26", "inc-1")
			if tc.claim != nil {
				keepClaim(t, db, "epyc-2", epoch, *tc.claim)
			}

			if err := s.Advance(t.Context(), AdvanceRequest{RolloutID: r.ID, Node: "epyc-2", To: PhasePending,
				RefuseKeptClaim: true}); err != nil {
				t.Fatalf("a retry was refused: %v", err)
			}
		})
	}
}

// A REGISTRATION CARRIES THE CLAIM ITS OWN NODE REPORTED, and none an earlier
// registration did.
func TestARegistrationCarriesOnlyTheClaimOfItsOwnEpoch(t *testing.T) {
	db, s := open(t)

	epoch := registerNode(t, db, "epyc-1", "v0.3.26", "inc-1")
	keepClaim(t, db, "epyc-1", epoch, cordoned)

	regs, err := s.Registrations(t.Context())
	if err != nil {
		t.Fatalf("Registrations: %v", err)
	}

	if len(regs) != 1 || regs[0].UpgradeClaim != cordoned {
		t.Fatalf("the registration carries %+v, want the cordoned claim", regs)
	}

	registerNode(t, db, "epyc-1", "v0.3.26", "inc-2")

	regs, err = s.Registrations(t.Context())
	if err != nil {
		t.Fatalf("Registrations: %v", err)
	}

	if len(regs) != 1 || regs[0].UpgradeClaim.State != upgradeclaim.StateUnknown {
		t.Fatalf("a registration that has not reported carries %+v, want the unknown claim", regs[0].UpgradeClaim)
	}
}

// A TRANSACTION THAT NEVER STAGED IS THE HOST'S TO ABANDON, so the coordinator
// tells its host to move as before: refusing it would wedge the host until a
// person resumed what its next upgrade abandons by itself.
func TestTheCoordinatorDispatchesAHostWhoseTransactionNeverStaged(t *testing.T) {
	db, s := open(t)

	clock := func() time.Time { return time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC) }

	fleet := &fakeFleet{}
	fleet.set("epyc-1", "v0.3.26", 14, true)

	epoch := registerNode(t, db, "epyc-1", "v0.3.26", "inc-1")
	if epoch != fleet.hosts[0].Epoch {
		t.Fatalf("the ledger's epoch %d is not the fleet's %d, so the claim would not be read", epoch,
			fleet.hosts[0].Epoch)
	}

	keepClaim(t, db, "epyc-1", epoch, upgradeclaim.Claim{State: upgradeclaim.StateHeld,
		Kind: upgradeclaim.KindHostUpgrade, Step: "claimed", RolloutID: "an-earlier-rollout"})

	if _, err := s.Start(t.Context(), StartRequest{
		TargetVersion: targetVersion, TargetDigest: targetDigest, PriorVersion: "v0.3.26",
		Policy: DefaultPolicy(), CreatedBy: "ops", Nodes: []string{"epyc-1"},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	dispatch := &fakeDispatcher{}
	c := NewCoordinator(New(db, WithClock(clock)), fleet, dispatch, targetVersion, 14,
		WithCoordinatorClock(clock), WithCoordinatorLogger(slog.New(slog.DiscardHandler)))

	tick(t, c) // controller
	tick(t, c)

	if len(dispatch.told) != 1 {
		t.Fatalf("a host whose transaction never staged was not told to move: %v", dispatch.told)
	}
}

// THE COORDINATOR DOES NOT TELL A HOST THAT KEEPS ITS CLAIM TO MOVE: it records
// the claim and what clears it as the refusal, backs off, and tells the host once
// its node reports the claim released.
func TestTheCoordinatorRecordsAKeptClaimInsteadOfDispatching(t *testing.T) {
	db, s := open(t)

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	fleet := &fakeFleet{}
	fleet.set("epyc-1", "v0.3.26", 14, true)

	epoch := registerNode(t, db, "epyc-1", "v0.3.26", "inc-1")
	if epoch != fleet.hosts[0].Epoch {
		t.Fatalf("the ledger's epoch %d is not the fleet's %d", epoch, fleet.hosts[0].Epoch)
	}

	keepClaim(t, db, "epyc-1", epoch, cordoned)

	r, err := s.Start(t.Context(), StartRequest{
		TargetVersion: targetVersion, TargetDigest: targetDigest, PriorVersion: "v0.3.26",
		Policy: DefaultPolicy(), CreatedBy: "ops", Nodes: []string{"epyc-1"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	store := New(db, WithClock(clock))
	dispatch := &fakeDispatcher{}
	c := NewCoordinator(store, fleet, dispatch, targetVersion, 14,
		WithCoordinatorClock(clock), WithCoordinatorLogger(slog.New(slog.DiscardHandler)))

	tick(t, c) // controller
	tick(t, c)

	if len(dispatch.told) != 0 {
		t.Fatalf("a host that keeps its upgrade claim was told to move: %v", dispatch.told)
	}

	refusal := refusalOf(t, store, r)
	if !strings.Contains(refusal, ErrClaimKept.Error()) || !strings.Contains(refusal, "billet host-upgrade --resume") {
		t.Fatalf("the refusal recorded is %q, want the kept claim and its remedy", refusal)
	}

	if got := phaseOf(t, store, r); got != PhasePending {
		t.Fatalf("the host is %s, want pending", got)
	}

	// RELEASED, and past the backoff, the host is told.
	keepClaim(t, db, "epyc-1", epoch, upgradeclaim.Claim{State: upgradeclaim.StateNone})

	now = now.Add(retryAfter + time.Minute)

	tick(t, c)

	if len(dispatch.told) != 1 {
		t.Fatalf("a host whose claim was released was not told to move: %v", dispatch.told)
	}
}

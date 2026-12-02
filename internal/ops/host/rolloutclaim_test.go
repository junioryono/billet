package host

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/rollout"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/upgradeclaim"
)

// cordonedClaim is what a host keeps after a rollback that could not be proved,
// its failure carrying a line break a node could send.
var cordonedClaim = upgradeclaim.Claim{
	State: upgradeclaim.StateHeld, Kind: upgradeclaim.KindHostUpgrade,
	Dir: "/var/lib/billet/upgrades/upgrade-20261202T092212Z", Step: "rolled_back",
	Failure: "starting billet-node.service\nthe unit did not stay up", RolloutID: "fbe0c4e715279bb6",
	FromVersion: "v0.53.0", ToVersion: "v0.54.0",
}

// keptClaimLedger stages what an operator met on 2026-12-02 (#1256): a host the
// rollout shows rolled back, whose node reports the claim its cordoned
// transaction kept.
func keptClaimLedger(t *testing.T, node string, claim upgradeclaim.Claim) (*rollout.Store, string, string) {
	t.Helper()

	stateDir := ledgertest.Dir(t)
	cfgPath := writeCAConfig(t, stateDir)

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	store := rollout.New(db)

	r, err := store.Start(t.Context(), rollout.StartRequest{
		TargetVersion: "v0.54.0",
		TargetDigest:  "b0dd6ea60e9ba0bfb28ac1cbcdd39b3a3d1a2eaf8b8dd48d9e2a2e0d3c4b5a69",
		CreatedBy:     "the test",
		Nodes:         []string{node},
	})
	if err != nil {
		t.Fatalf("start a rollout: %v", err)
	}

	for _, to := range []rollout.Phase{rollout.PhaseDraining, rollout.PhaseRollingBack, rollout.PhaseRolledBack} {
		if err := store.Advance(t.Context(), rollout.AdvanceRequest{RolloutID: r.ID, Node: node, To: to}); err != nil {
			t.Fatalf("advance to %s: %v", to, err)
		}
	}

	epoch := registerStatusNode(t, db, node, "v0.53.0", statusDigestA, "inc-1")
	keepStatusClaim(t, db, node, epoch, claim)

	return store, cfgPath, r.ID
}

// keepStatusClaim keeps the claim a host's node reported under epoch, as the
// plane does through the allocator.
func keepStatusClaim(t *testing.T, db *state.DB, node string, epoch int64, claim upgradeclaim.Claim) {
	t.Helper()

	encoded, err := upgradeclaim.Encode(claim)
	if err != nil {
		t.Fatalf("encode the claim: %v", err)
	}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 64, MaxMemory: 256 * config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	if err := a.RecordUpgradeClaim(t.Context(), node, epoch, encoded); err != nil {
		t.Fatalf("keep %s's claim: %v", node, err)
	}
}

// `billet rollout retry` IS REFUSED FOR A HOST THAT WOULD REFUSE IT (#1256): the
// refusal names what keeps the claim and the commands that clear it, and the
// host stays rolled back.
func TestRolloutRetryIsRefusedForAHostThatKeepsItsUpgradeClaim(t *testing.T) {
	const node = "epyc-1"

	store, cfgPath, rolloutID := keptClaimLedger(t, node, cordonedClaim)

	var err error

	capture(t, func() {
		err = Rollout(t.Context(), processEnv(), []string{"retry", "--config", cfgPath, node})
	})

	if !errors.Is(err, rollout.ErrClaimKept) {
		t.Fatalf("billet rollout retry answered %v, want ErrClaimKept", err)
	}

	for _, says := range []string{"at step rolled_back", "`billet host-upgrade --resume`",
		"`billet rollout retry epyc-1`"} {
		if !strings.Contains(err.Error(), says) {
			t.Errorf("the refusal does not say %q: %v", says, err)
		}
	}

	if got := phaseOf(t, store, rolloutID, node); got != rollout.PhaseRolledBack {
		t.Errorf("a refused retry left %s as %s", node, got)
	}

	// AND ONCE THE NODE REPORTS IT RELEASED, THE RETRY IS TAKEN.
	_, cfgPath2, rolloutID2 := keptClaimLedger(t, node, upgradeclaim.Claim{State: upgradeclaim.StateNone})
	_ = rolloutID2

	capture(t, func() {
		err = Rollout(t.Context(), processEnv(), []string{"retry", "--config", cfgPath2, node})
	})

	if err != nil {
		t.Fatalf("a retry of a host with no claim was refused: %v", err)
	}
}

// THE STATUS NAMES EVERY HOST THAT KEEPS ITS CLAIM, what keeps it and how to
// clear it, each on its own line with a node's text escaped; and says nothing of
// a host with none.
func TestRolloutStatusNamesAKeptClaimAndHowToClearIt(t *testing.T) {
	store, _, _ := keptClaimLedger(t, "epyc-1", cordonedClaim)

	var err error

	out := capture(t, func() { err = printKeptClaims(t.Context(), processEnv(), store, nil) })
	if err != nil {
		t.Fatalf("printKeptClaims: %v", err)
	}

	for _, says := range []string{"upgrade claims held", "  epyc-1  a billet host-upgrade transaction kept",
		`starting billet-node.service\nthe unit did not stay up`, "to clear it: on epyc-1",
		"`billet host-upgrade --resume`"} {
		if !strings.Contains(out, says) {
			t.Errorf("the status does not say %q:\n%s", says, out)
		}
	}

	if strings.Contains(out, "service\nthe unit") {
		t.Errorf("a node's line break reached the report raw:\n%s", out)
	}

	quiet, _, _ := keptClaimLedger(t, "epyc-2", upgradeclaim.Claim{State: upgradeclaim.StateNone})

	if out := capture(t, func() { err = printKeptClaims(t.Context(), processEnv(), quiet, nil) }); out != "" || err != nil {
		t.Errorf("a fleet with no kept claim printed %q, %v", out, err)
	}

	// A HOST THE OPEN ROLLOUT IS MOVING HOLDS ITS OWN TRANSACTION'S CLAIM while that
	// runs, so it is marked so and its remedy is for an updater that stopped; and a
	// claim the host releases by itself is not one anybody must clear.
	out = capture(t, func() {
		err = printKeptClaims(t.Context(), processEnv(), store, map[string]bool{"epyc-1": true})
	})
	if err != nil || !strings.Contains(out, "epyc-1 (this rollout is moving it)") ||
		!strings.Contains(out, "if its updater stopped: on epyc-1") || strings.Contains(out, "to clear it") ||
		strings.Contains(out, "rollout retry") {
		t.Errorf("a host the rollout is moving was listed as %q, %v", out, err)
	}

	for _, claim := range []upgradeclaim.Claim{
		{State: upgradeclaim.StateHeld, Kind: upgradeclaim.KindConvergeGuard},
		{State: upgradeclaim.StateHeld, Kind: upgradeclaim.KindHostUpgrade, Step: "claimed"},
	} {
		released, _, _ := keptClaimLedger(t, "epyc-3", claim)
		if out := capture(t, func() { err = printKeptClaims(t.Context(), processEnv(), released, nil) }); out != "" ||
			err != nil {
			t.Errorf("a claim the host releases by itself (%+v) was listed: %q, %v", claim, out, err)
		}
	}
}

// A HOST IS MOVING FROM THE MOMENT IT IS TOLD TO UNTIL IT SETTLES, its rollback
// included; a host waiting, settled or set aside is not.
func TestAHostIsMovingUntilItSettles(t *testing.T) {
	t.Parallel()

	var nodes []rollout.Node

	want := map[string]bool{}

	for _, phase := range []rollout.Phase{rollout.PhasePending, rollout.PhaseDraining, rollout.PhaseReadyToInstall,
		rollout.PhaseInstalling, rollout.PhaseVerifying, rollout.PhaseCommitted, rollout.PhaseRollingBack,
		rollout.PhaseRolledBack, rollout.PhaseBlocked, rollout.PhaseDecommissioned, rollout.PhaseExempt} {
		nodes = append(nodes, rollout.Node{Node: string(phase), Phase: phase})
	}

	for _, phase := range []rollout.Phase{rollout.PhaseDraining, rollout.PhaseReadyToInstall, rollout.PhaseInstalling,
		rollout.PhaseVerifying, rollout.PhaseRollingBack} {
		want[string(phase)] = true
	}

	if got := movingHosts(nodes); !maps.Equal(got, want) {
		t.Fatalf("moving hosts are %v, want %v", got, want)
	}
}

// THE JSON REPORT CARRIES EACH REGISTRATION'S CLAIM: a held one with its remedy,
// and one never reported as "unknown", never as an empty state.
func TestRolloutStatusJSONCarriesTheUpgradeClaim(t *testing.T) {
	store, _, _ := keptClaimLedger(t, "epyc-1", cordonedClaim)

	report, err := buildRolloutStatusReport(t.Context(), store, "")
	if err != nil {
		t.Fatalf("buildRolloutStatusReport: %v", err)
	}

	if len(report.Registrations) != 1 {
		t.Fatalf("registrations: %+v", report.Registrations)
	}

	claim := report.Registrations[0].UpgradeClaim
	if claim.State != "held" || claim.Step != "rolled_back" || claim.RolloutID != "fbe0c4e715279bb6" ||
		!strings.Contains(claim.Remedy, "`billet host-upgrade --resume`") {
		t.Errorf("the report carries %+v", claim)
	}

	if unknown := statusClaim("epyc-1", upgradeclaim.Claim{}); unknown.State != "unknown" || unknown.Remedy != "" {
		t.Errorf("a claim never reported reads %+v", unknown)
	}
}

package nodeplane_test

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/nodeclient"
	"github.com/junioryono/billet/internal/nodeplane"
	"github.com/junioryono/billet/internal/rollout"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/state/ledgertest"
	"github.com/junioryono/billet/internal/upgradeclaim"
)

var heldReport = nodeapi.UpgradeClaimRequest{State: "held", Kind: "host-upgrade",
	Dir: "/var/lib/billet/upgrades/upgrade-1", Step: "rolled_back", Failure: "the node did not start",
	RolloutID: "r1", FromVersion: "v0.53.0", ToVersion: "v0.54.0"}

// A CLAIM REPORT REACHES THE LEDGER UNDER THE EPOCH OF THE REGISTRATION THAT MADE
// IT, ONCE A CHANGE (#1256): a report that repeats the last one writes nothing, a
// changed one writes again, and after the node registers again the same report is
// written under the new epoch.
func TestAnUpgradeClaimIsKeptUnderItsRegistrationOnceAChange(t *testing.T) {
	t.Parallel()

	reg := &fakeRegistrar{}
	_, base := serve(t, &fakeStore{}, nodeplane.WithRegistrar(reg))
	c := dial(t, base)

	for range 3 {
		if err := c.ReportUpgradeClaim(t.Context(), heldReport); err != nil {
			t.Fatalf("ReportUpgradeClaim: %v", err)
		}
	}

	kept := reg.keptClaims()
	if len(kept) != 1 || kept[0].name != "n1" || kept[0].epoch != 1 {
		t.Fatalf("the ledger was handed %+v, want one claim for n1 at epoch 1", kept)
	}

	claim, err := upgradeclaim.Decode(kept[0].claim)
	if err != nil || claim.Step != "rolled_back" || !claim.Held() {
		t.Fatalf("the ledger was handed %q (%+v, %v)", kept[0].claim, claim, err)
	}

	if err := c.ReportUpgradeClaim(t.Context(), nodeapi.UpgradeClaimRequest{State: "none"}); err != nil {
		t.Fatalf("ReportUpgradeClaim: %v", err)
	}

	again := dial(t, base)
	if err := again.ReportUpgradeClaim(t.Context(), nodeapi.UpgradeClaimRequest{State: "none"}); err != nil {
		t.Fatalf("ReportUpgradeClaim from the new process: %v", err)
	}

	kept = reg.keptClaims()
	if len(kept) != 3 || kept[1].epoch != 1 || kept[2].epoch != 2 {
		t.Fatalf("the ledger was handed %+v, want the change at epoch 1 and the new registration's at 2", kept)
	}
}

// A REPORT THE PLANE CANNOT KEEP IS REFUSED, and nothing is written: one naming
// no state or one this release does not know, and one from a process another has
// replaced. One the ledger's fence says a registration since replaced made is
// not kept and is answered as unavailable, so its node reports again soon,
// and is not remembered, so the next report is written.
func TestAnUpgradeClaimTheLedgerCannotKeepIsRefused(t *testing.T) {
	t.Parallel()

	reg := &fakeRegistrar{}
	_, base := serve(t, &fakeStore{}, nodeplane.WithRegistrar(reg))
	old := dial(t, base)

	for _, bad := range []nodeapi.UpgradeClaimRequest{{}, {State: "maybe"}, {State: "held", Kind: "a kind nobody writes"},
		{State: "none", Step: "rolled_back"}} {
		if err := old.ReportUpgradeClaim(t.Context(), bad); !errors.Is(err, nodeclient.ErrRefused) {
			t.Errorf("the report %+v answered %v, want refused", bad, err)
		}
	}

	_ = dial(t, base)

	if err := old.ReportUpgradeClaim(t.Context(), heldReport); !errors.Is(err, nodeclient.ErrSuperseded) {
		t.Errorf("a replaced process's report answered %v, want superseded", err)
	}

	if kept := reg.keptClaims(); len(kept) != 0 {
		t.Fatalf("a refused report was kept: %+v", kept)
	}

	staleReg := &fakeRegistrar{claimErr: alloc.ErrUpgradeClaimStale}
	_, staleBase := serve(t, &fakeStore{}, nodeplane.WithRegistrar(staleReg))

	body, err := json.Marshal(heldReport)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	registerAt(t, staleBase, nodeapi.VersionUpgradeClaim, "current")

	for range 2 {
		if status, refusal := postAs(t, staleBase, "/v1/nodes/n1/upgrade-claim", "current", body); status !=
			http.StatusServiceUnavailable || refusal.Code != nodeapi.CodeUnavailable {
			t.Errorf("a report the ledger's fence refused answered %d %+v, want 503 unavailable", status, refusal)
		}
	}

	if tried := staleReg.claimCalls(); tried != 2 {
		t.Errorf("the ledger was asked %d times for two reports it refused, want 2: a refused write "+
			"was remembered as kept", tried)
	}
}

// A WRITE WHOSE OUTCOME IS NOT KNOWN IS FORGOTTEN: the ledger may hold what it was
// asked to keep, so a report the plane last kept is written again, never taken
// from memory as the ledger's.
func TestAnUpgradeClaimWriteThatFailedIsNotRemembered(t *testing.T) {
	t.Parallel()

	reg := &fakeRegistrar{}
	_, base := serve(t, &fakeStore{}, nodeplane.WithRegistrar(reg))
	c := dial(t, base)

	none := nodeapi.UpgradeClaimRequest{State: "none"}
	if err := c.ReportUpgradeClaim(t.Context(), none); err != nil {
		t.Fatalf("ReportUpgradeClaim: %v", err)
	}

	reg.failClaims(errors.New("the commit's answer was lost"))

	if err := c.ReportUpgradeClaim(t.Context(), heldReport); err == nil {
		t.Fatal("a report the ledger did not take answered nil")
	}

	reg.failClaims(nil)

	if err := c.ReportUpgradeClaim(t.Context(), none); err != nil {
		t.Fatalf("ReportUpgradeClaim: %v", err)
	}

	if kept := reg.keptClaims(); len(kept) != 2 {
		t.Fatalf("the ledger was handed %+v, want the first report and the one after the failed write", kept)
	}
}

// A REPORT FROM A REGISTRATION THAT NAMED NO PROCESS IS REFUSED: a claim decides a
// retry, so the plane takes one only from the process it holds the registration
// of.
func TestAnUpgradeClaimThatNamesNoProcessIsRefused(t *testing.T) {
	t.Parallel()

	reg := &fakeRegistrar{}
	_, base := serve(t, &fakeStore{}, nodeplane.WithRegistrar(reg))

	body, err := json.Marshal(heldReport)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	// A REQUEST NAMING NO PROCESS IS THE ROUTE'S OWN GUARD'S; this is a
	// registration that named none, which leaves every process passing it.
	registerAt(t, base, nodeapi.VersionUpgradeClaim, "")

	if status, refusal := postAs(t, base, "/v1/nodes/n1/upgrade-claim", "any", body); status != http.StatusForbidden ||
		refusal.Code != nodeapi.CodeRefused {
		t.Errorf("a report naming no process answered %d %+v, want 403 refused", status, refusal)
	}

	if kept := reg.keptClaims(); len(kept) != 0 {
		t.Fatalf("a report naming no process was kept: %+v", kept)
	}
}

// A REGISTRATION WHOSE WIRE DOES NOT CARRY THE REPORT HAS IT REFUSED, and nothing
// is written: a process at wire 73 cannot say what a claim at 74 means.
func TestAnUpgradeClaimFromAWireThatDoesNotCarryItIsRefused(t *testing.T) {
	t.Parallel()

	reg := &fakeRegistrar{}
	_, base := serve(t, &fakeStore{}, nodeplane.WithRegistrar(reg))

	body, err := json.Marshal(heldReport)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	registerAt(t, base, nodeapi.VersionUpgradeClaim-1, "older")

	status, refusal := postAs(t, base, "/v1/nodes/n1/upgrade-claim", "older", body)
	if status != http.StatusForbidden || refusal.Code != nodeapi.CodeRefused {
		t.Errorf("a report from wire %d answered %d %+v, want 403 refused", nodeapi.VersionUpgradeClaim-1, status,
			refusal)
	}

	if kept := reg.keptClaims(); len(kept) != 0 {
		t.Fatalf("a report its wire does not carry was kept: %+v", kept)
	}

	registerAt(t, base, nodeapi.VersionUpgradeClaim, "current")

	if status, refusal := postAs(t, base, "/v1/nodes/n1/upgrade-claim", "current", body); status !=
		http.StatusNoContent {
		t.Fatalf("a report at wire %d answered %d %+v", nodeapi.VersionUpgradeClaim, status, refusal)
	}

	if kept := reg.keptClaims(); len(kept) != 1 {
		t.Fatalf("a report at its own wire was not kept: %+v", kept)
	}
}

// THROUGH THE REAL CLIENT, WIRE, PLANE AND LEDGER, a held claim a node reports is
// what the rollout reads for that host, and a registration that has not reported
// reads as unknown.
func TestAReportedClaimIsWhatTheRolloutReads(t *testing.T) {
	t.Parallel()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tier := config.Tier{Label: "billet-2vcpu", Provider: config.ProviderDocker, GuestOS: config.GuestLinux,
		VCPU: 1, Memory: 8 * config.GiB, Image: "ubuntu-2404-x64"}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 256, MaxMemory: 2048 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	log := slog.New(slog.DiscardHandler)
	p := nodeplane.New(log, deployment, time.Minute, nodeplane.WithRegistrar(a),
		nodeplane.WithTierCatalog([]config.Tier{tier}))
	srv := httptest.NewServer(nodeplane.Handler(log, p, a, nil))
	t.Cleanup(srv.Close)

	c := dial(t, srv.URL)

	if err := c.ReportUpgradeClaim(t.Context(), heldReport); err != nil {
		t.Fatalf("ReportUpgradeClaim: %v", err)
	}

	store := rollout.New(db)

	regs, err := store.Registrations(t.Context())
	if err != nil || len(regs) != 1 {
		t.Fatalf("Registrations: %+v, %v", regs, err)
	}

	if got := regs[0].UpgradeClaim; !got.Held() || got.Step != "rolled_back" || got.RolloutID != "r1" {
		t.Fatalf("the rollout reads %+v for the host, want the held claim it reported", got)
	}

	_ = dial(t, srv.URL)

	regs, err = store.Registrations(t.Context())
	if err != nil || len(regs) != 1 || regs[0].UpgradeClaim.State != upgradeclaim.StateUnknown {
		t.Fatalf("a registration that has not reported reads %+v, %v; want the unknown claim", regs, err)
	}
}

package host

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/hostupgrade"
	"github.com/junioryono/billet/internal/state"
)

// A DOWNGRADE IS REFUSED UNLESS ASKED FOR BY NAME, AND ONLY A PROVED ONE.
//
// The ledger's release watermark is the backstop; this is the answer before a
// drain. A development build cannot be ordered against a release and is neither
// refused nor waved through on that basis — "could not tell" must not become
// "no" in either direction.
func TestADowngradeIsRefusedUnlessNamed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		target, running string
		allowed         bool
		refused         bool
	}{
		{"v0.4.0", "v0.5.0", false, true},
		{"v0.4.0", "v0.5.0", true, false},
		{"v0.5.0", "v0.5.0", false, false},
		{"v0.6.0", "v0.5.0", false, false},
		{"v0.4.0", "(devel)", false, false},
		{"(devel)", "v0.5.0", false, false},
		// THE SHAPE A RELEASE BINARY HAD, through v0.9.1: the running release
		// without its v against a rollout's tag. This pair was could-not-tell and
		// the downgrade went through (2026-09-05).
		{"v0.9.0", "0.9.1", false, true},
		{"0.9.0", "v0.9.1", false, true},
		{"v0.9.1", "0.9.1", false, false},
		{"v0.9.2", "0.9.1", false, false},
	}

	for _, c := range cases {
		err := checkDowngrade(c.target, c.running, c.allowed)

		if got := errors.Is(err, ErrDowngrade); got != c.refused {
			t.Errorf("checkDowngrade(%q, %q, allowed=%v) refused=%v, want %v (err %v)",
				c.target, c.running, c.allowed, got, c.refused, err)
		}
	}
}

// A DOWNGRADE ROLLOUT TO A RELEASE THAT CANNOT SEE ITSELF ON THE TARGET IS
// REFUSED, and the refusal names the one-host-at-a-time way. Releases before
// v0.9.2 compare their bare version with the rollout's tag and never converge the
// controller, so no node would ever be told; this binary cannot mend that one.
func TestADowngradeRolloutToASelfBlindReleaseIsRefused(t *testing.T) {
	t.Parallel()

	for _, target := range []string{"v0.9.1", "v0.9.0", "v0.6.0"} {
		err := checkConvergibleDowngrade(target)
		if !errors.Is(err, ErrDowngrade) || !strings.Contains(err.Error(), "host-upgrade --version "+target) {
			t.Errorf("a downgrade rollout to %s was not refused with the by-hand route: %v", target, err)
		}
	}

	for _, target := range []string{"v0.9.2", "v0.10.0", "(devel)"} {
		if err := checkConvergibleDowngrade(target); err != nil {
			t.Errorf("a downgrade rollout to %s was refused: %v", target, err)
		}
	}
}

// THE PERMISSION TRAVELS ON THE JOURNAL, AND THE HOST READS IT FROM THERE.
//
// Migrate lowers the watermark only for a transaction that carries the flag, and
// a resumed transaction is built from the journal alone — so a host built from a
// journal that says nothing must lower nothing, and one built from a journal that
// carries the flag must lower to exactly the release it is installing.
func TestTheSystemdHostLowersTheWatermarkOnlyWhenTheJournalSaysSo(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{}

	plain := newSystemdHost(processEnv(), cfg, "", "/staged/billet", &hostupgrade.Journal{ToVersion: "v0.4.0"})
	if plain.downgradeTo != "" {
		t.Errorf("a journal without the flag set downgradeTo = %q", plain.downgradeTo)
	}

	if none := newSystemdHost(processEnv(), cfg, "", "/staged/billet", nil); none.downgradeTo != "" {
		t.Errorf("no journal set downgradeTo = %q", none.downgradeTo)
	}

	asked := newSystemdHost(processEnv(), cfg, "", "/staged/billet",
		&hostupgrade.Journal{FromVersion: "v0.5.0", ToVersion: "v0.4.0", AllowDowngrade: true})
	if asked.downgradeTo != "v0.4.0" {
		t.Errorf("a journal with the flag set downgradeTo = %q, want v0.4.0", asked.downgradeTo)
	}

	// THE FLAG ON AN UPGRADE, OR ON A PAIR THAT CANNOT BE ORDERED, MOVES NOTHING:
	// writing the newer release before the probe would, on an external ledger
	// with no snapshot, leave a rolled-back host refused by its own mark.
	for name, j := range map[string]*hostupgrade.Journal{
		"an upgrade":     {FromVersion: "v0.5.0", ToVersion: "v0.6.0", AllowDowngrade: true},
		"the same":       {FromVersion: "v0.5.0", ToVersion: "v0.5.0", AllowDowngrade: true},
		"could not tell": {FromVersion: "(devel)", ToVersion: "v0.4.0", AllowDowngrade: true},
	} {
		if h := newSystemdHost(processEnv(), cfg, "", "/staged/billet", j); h.downgradeTo != "" {
			t.Errorf("%s with the flag set downgradeTo = %q", name, h.downgradeTo)
		}
	}
}

// THE DOWNGRADE CHECK RUNS BEFORE THE CLAIM. After stageClaim the machine has
// been claimed and a journal written; refusing there leaves a recovery directory
// per refused attempt on a host a rollout retries every few minutes, and the
// whole point of the check is to refuse without touching anything.
func TestTheDowngradeCheckPrecedesTheClaim(t *testing.T) {
	fn := findFunc(t, "actOnResolved")

	check, claim := -1, -1

	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		switch calleeName(call) {
		case "checkDowngrade":
			if check < 0 {
				check = int(call.Pos())
			}
		case "stageClaim":
			if claim < 0 {
				claim = int(call.Pos())
			}
		}

		return true
	})

	if check < 0 || claim < 0 {
		t.Fatalf("actOnResolved calls checkDowngrade at %d and stageClaim at %d; both must be "+
			"present", check, claim)
	}

	if check > claim {
		t.Fatal("actOnResolved claims the machine before it checks for a downgrade")
	}
}

// AN EXTERNAL LEDGER IS KNOWN TO THE HOST FROM THE CONFIG, because the migrate
// step that lowers the mark on a local ledger is skipped there and the probe step
// has to do it instead, through the operator handle rather than the read-only
// probe the maintenance open returns on PostgreSQL.
func TestTheHostKnowsWhetherItsLedgerIsExternal(t *testing.T) {
	t.Parallel()

	local := newSystemdHost(processEnv(), &config.Config{Server: &config.ServerConfig{}}, "", "/staged/billet", nil)
	if local.external {
		t.Error("a SQLite control plane read as an external ledger")
	}

	postgres := newSystemdHost(processEnv(), &config.Config{Server: &config.ServerConfig{
		State: &config.StateConfig{Backend: config.StatePostgres},
	}}, "", "/staged/billet", nil)
	if !postgres.external {
		t.Error("a PostgreSQL control plane read as a local ledger")
	}
}

// THE MARK IS LOWERED BEFORE THE CANDIDATE IS ASKED ANYTHING, at the migrate step
// on a local ledger and at the probe step on an external one, through the handle
// each ledger allows. Asserted by order against a candidate that records when it
// was run, because the failure is the lowering happening after the probe that
// the higher mark refuses, or not at all.
func TestTheMarkIsLoweredBeforeTheCandidateIsProbed(t *testing.T) {
	record := filepath.Join(t.TempDir(), "record")

	prevLower, prevBinary := lowerReleaseWatermark, installedBinary
	lowerReleaseWatermark = func(_ context.Context, _ *config.Config, external bool,
		release string,
	) error {
		f, err := os.OpenFile(record, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}

		defer func() { _ = f.Close() }()

		_, err = fmt.Fprintf(f, "lower external=%v to %s\n", external, release)

		return err
	}
	installedBinary = filepath.Join(t.TempDir(), "billet")
	t.Cleanup(func() { lowerReleaseWatermark, installedBinary = prevLower, prevBinary })

	// THE STAND-IN ANSWERS THE USAGE QUESTION TOO, and records it as its own step,
	// because the probe now asks a server or node candidate which protocol it
	// speaks before running it; the lowering has to precede both.
	if err := forkSafeWriteFile(installedBinary, []byte("#!/bin/sh\n"+
		"if [ \"$2\" = -h ]; then printf 'usage %s\\n' \"$1\" >> "+record+
		"; echo '  -upgrade-probe-hold'; exit 0; fi\n"+
		"printf 'candidate %s\\n' \"$1\" >> "+record+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	journal := &hostupgrade.Journal{FromVersion: "v0.5.0", ToVersion: "v0.4.0", AllowDowngrade: true}

	external := newSystemdHost(processEnv(), &config.Config{Server: &config.ServerConfig{
		State: &config.StateConfig{Backend: config.StatePostgres},
	}}, "", "/staged/billet", journal)
	if err := external.ProbeReady(t.Context()); err != nil {
		t.Fatalf("ProbeReady on an external ledger: %v", err)
	}

	local := newSystemdHost(processEnv(), &config.Config{Server: &config.ServerConfig{}}, "", "/staged/billet",
		journal)
	if err := local.Migrate(t.Context()); err != nil {
		t.Fatalf("Migrate on a local ledger: %v", err)
	}

	body, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}

	want := "lower external=true to v0.4.0\nusage server\ncandidate server\n" +
		"lower external=false to v0.4.0\ncandidate check\n"
	if string(body) != want {
		t.Errorf("the steps ran as:\n%s\nwant:\n%s", body, want)
	}
}

// AN EXTERNAL LEDGER IS LOWERED THROUGH THE OPERATOR HANDLE AND A LOCAL ONE
// THROUGH THE MAINTENANCE HANDLE, proved against the real chooser with both
// openers replaced: the PostgreSQL maintenance open is a read-only probe, and a
// chooser that picked it would fail every external downgrade at the write.
func TestTheLoweringPicksTheHandleTheLedgerAllows(t *testing.T) {
	var opened []string

	prevMaintenance, prevAdmin := lowerThroughMaintenance, lowerThroughAdmin

	// THE BINDINGS THEMSELVES, before they are replaced: a test that only
	// replaced them would pass with the two swapped in production.
	if reflect.ValueOf(prevAdmin).Pointer() != reflect.ValueOf(openStateAdmin).Pointer() ||
		reflect.ValueOf(prevMaintenance).Pointer() != reflect.ValueOf(openStateMaintenance).Pointer() {
		t.Fatal("the lowering's openers are not openStateAdmin and openStateMaintenance")
	}
	t.Cleanup(func() { lowerThroughMaintenance, lowerThroughAdmin = prevMaintenance, prevAdmin })

	refuse := errors.New("recorded")
	lowerThroughMaintenance = func(context.Context, *config.Config) (*state.DB, error) {
		opened = append(opened, "maintenance")

		return nil, refuse
	}
	lowerThroughAdmin = func(context.Context, *config.Config) (*state.DB, error) {
		opened = append(opened, "admin")

		return nil, refuse
	}

	cfg := &config.Config{Server: &config.ServerConfig{}}

	if err := lowerReleaseWatermark(t.Context(), cfg, true, "v0.4.0"); !errors.Is(err, refuse) {
		t.Fatalf("the external lowering did not reach an opener: %v", err)
	}

	if err := lowerReleaseWatermark(t.Context(), cfg, false, "v0.4.0"); !errors.Is(err, refuse) {
		t.Fatalf("the local lowering did not reach an opener: %v", err)
	}

	if got := fmt.Sprint(opened); got != "[admin maintenance]" {
		t.Errorf("the lowering opened %s, want the operator handle for an external ledger and "+
			"the maintenance handle for a local one", got)
	}
}

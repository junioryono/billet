package host

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/ops/sealingops"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/state"
)

// runSealingKeys runs `billet sealing` with args, as an operator on the host whose
// config the args name, and answers what it printed.
func runSealingKeys(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer

	err := sealingops.Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out, Getenv: os.Getenv}, args)

	return out.String(), err
}

// exportedKeys exports the keys of the host at cfgPath into a directory of their own,
// apart from every ledger archive, and answers the archive's path.
func exportedKeys(t *testing.T, cfgPath string) string {
	t.Helper()

	parent := filepath.Join(t.TempDir(), "key-archives")

	out, err := runSealingKeys(t, "key", "export", "--config", cfgPath, "--to", parent)
	if err != nil || !strings.Contains(out, "Wrote the key archive") {
		t.Fatalf("key export: %v\n%s", err, out)
	}

	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 1 {
		t.Fatalf("the export left %d entries: %v", len(entries), err)
	}

	return filepath.Join(parent, entries[0].Name())
}

// controllerOpen opens a sealed value as the control plane of the host at cfgPath does:
// through its own allocator over db, a handle that is a standby or holds the claim, and
// the ring the assembly builds over that host's own key files.
func controllerOpen(t *testing.T, cfgPath, deployment string, db *state.DB, v sealedValue) (string, error) {
	t.Helper()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, cfg.Tiers)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	dk, err := a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets), v.Owner)
	if err != nil {
		t.Fatalf("ExistingDataKey: %v", err)
	}

	opened, err := app.SealingRing(t.Context(), cfg, deployment, a).OpenValue(t.Context(), dataKeyPlaceOf(dk),
		dk.Wrapped, sealedPlace(v.Owner, dk.ID), v.Sealed)

	return string(opened.Reveal()), err
}

// A PROMOTED STANDBY OPENS WHAT ITS PREDECESSOR SEALED ONCE IT HOLDS THE KEYS, and nothing
// before (#1024). An active/passive pair shares one PostgreSQL ledger and keeps an
// identity directory on each host: the ledger carries the wrapped data keys and never a
// key-encryption key, so a standby that never imported the keys opens nothing, before
// its promotion and after it, and opens everything once it has; and after a rotation on
// either host, the other opens nothing the rotation re-wrapped until it imports again.
func TestAPromotedStandbyOpensWhatItsPredecessorSealedOnceItHoldsTheKeys(t *testing.T) {
	f := newPostgresFixture(t)
	dsn := state.DSN(f.dsn)

	keyID, v := sealedSecret(t, f.backupFixture, "promoted-value")
	archive := exportedKeys(t, f.configPath)

	// THE ACTIVE CONTROLLER, host A: the claim held on a session of its own.
	active, err := state.OpenPostgres(t.Context(), f.stateDir, dsn)
	if err != nil {
		t.Fatalf("open host A's ledger: %v", err)
	}

	claimA, err := active.ClaimController(t.Context(), "host-a", f.deployment)
	if err != nil {
		t.Fatalf("host A's claim: %v", err)
	}

	if got, err := controllerOpen(t, f.configPath, f.deployment, active, v); err != nil || got != "promoted-value" {
		t.Fatalf("the active controller opened %q, %v", got, err)
	}

	// THE STANDBY, host B: the same deployment, an identity directory of its own, and no
	// key file.
	standbyDir := filepath.Join(t.TempDir(), "standby")
	if _, err := state.AdoptDeploymentID(standbyDir, f.deployment); err != nil {
		t.Fatalf("AdoptDeploymentID: %v", err)
	}

	standbyCfg := pgConfig(t, standbyDir, f.keyPath)

	standby, err := state.OpenPostgresStandby(t.Context(), standbyDir, dsn)
	if err != nil {
		t.Fatalf("open host B as a standby: %v", err)
	}

	if _, err := controllerOpen(t, standbyCfg, f.deployment, standby, v); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Fatalf("a standby without the keys opened the value: %v", err)
	}

	// HOST A GOES: its session ends, and with it the claim.
	if err := active.Close(); err != nil {
		t.Fatalf("close host A: %v", err)
	}

	claimB, err := standby.ClaimController(t.Context(), "host-b", f.deployment)
	if err != nil {
		t.Fatalf("host B's promotion: %v", err)
	}

	if claimB.Epoch <= claimA.Epoch {
		t.Fatalf("host B claimed at epoch %d, not after host A's %d", claimB.Epoch, claimA.Epoch)
	}

	// PROMOTED, AND STILL WITHOUT THE KEYS: a promotion carries the ledger and never a key.
	if _, err := controllerOpen(t, standbyCfg, f.deployment, standby, v); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Fatalf("a promoted standby without the keys opened the value: %v", err)
	}

	if err := standby.Close(); err != nil {
		t.Fatalf("close host B: %v", err)
	}

	out, err := runSealingKeys(t, "key", "import", "--config", standbyCfg, "--from", archive)
	if err != nil || !strings.Contains(out, "imported sealing key "+keyID) {
		t.Fatalf("key import on host B: %v\n%s", err, out)
	}

	promoted := reclaim(t, standbyDir, dsn, "host-b", f.deployment)

	if got, err := controllerOpen(t, standbyCfg, f.deployment, promoted, v); err != nil || got != "promoted-value" {
		t.Fatalf("the promoted standby, holding the keys, opened %q, %v", got, err)
	}

	if err := promoted.Close(); err != nil {
		t.Fatalf("close host B: %v", err)
	}

	// A ROTATION ON THE NEW CONTROLLER re-wraps every data key under a key only it holds:
	// the old controller, now its standby, opens nothing until it imports again, and the
	// rotated key still opens the old value.
	out, err = runSealingKeys(t, "key", "rotate", "--config", standbyCfg, "--by", "bob")
	if err != nil || !strings.Contains(out, "data keys were re-wrapped") {
		t.Fatalf("key rotate on host B: %v\n%s", err, out)
	}

	formerActive, err := state.OpenPostgresStandby(t.Context(), f.stateDir, dsn)
	if err != nil {
		t.Fatalf("open host A as a standby: %v", err)
	}

	if _, err := controllerOpen(t, f.configPath, f.deployment, formerActive, v); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Fatalf("host A opened a value re-wrapped under a key it never imported: %v", err)
	}

	if err := formerActive.Close(); err != nil {
		t.Fatalf("close host A: %v", err)
	}

	rotated := exportedKeys(t, standbyCfg)

	if out, err := runSealingKeys(t, "key", "import", "--config", f.configPath, "--from", rotated); err != nil {
		t.Fatalf("key import on host A: %v\n%s", err, out)
	}

	formerActive, err = state.OpenPostgresStandby(t.Context(), f.stateDir, dsn)
	if err != nil {
		t.Fatalf("open host A as a standby: %v", err)
	}
	defer func() { _ = formerActive.Close() }()

	if got, err := controllerOpen(t, f.configPath, f.deployment, formerActive, v); err != nil || got != "promoted-value" {
		t.Errorf("host A, holding the rotated key, opened %q, %v", got, err)
	}
}

// reclaim opens the host's ledger again and takes the claim, as a restarted controller
// does.
func reclaim(t *testing.T, stateDir string, dsn state.DSN, holder, deployment string) *state.DB {
	t.Helper()

	db, err := state.OpenPostgres(t.Context(), stateDir, dsn)
	if err != nil {
		t.Fatalf("open %s's ledger: %v", holder, err)
	}

	if _, err := db.ClaimController(t.Context(), holder, deployment); err != nil {
		_ = db.Close()

		t.Fatalf("%s's claim: %v", holder, err)
	}

	return db
}

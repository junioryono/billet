package host

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// controllerHandle is how a controller opens what is sealed: its allocator over its ledger
// handle and the ring the assembly builds over its host's own key files, built once and
// kept for the whole test. A control plane builds a ring for each operation, so a ring
// held across an import and still opening is the harder case of the two.
type controllerHandle struct {
	a    *alloc.Allocator
	ring sealing.Ring
}

// controllerOf is the handle of the host at cfgPath over db, a handle that is a standby or
// holds the claim.
func controllerOf(t *testing.T, cfgPath, deployment string, db *state.DB) controllerHandle {
	t.Helper()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, cfg.Tiers)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	return controllerHandle{a: a, ring: app.SealingRing(t.Context(), cfg, deployment, a)}
}

// open opens v through the handle's own ring, reading its owner's data key from the ledger.
func (h controllerHandle) open(t *testing.T, v sealedValue) (string, error) {
	t.Helper()

	dk, err := h.a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets), v.Owner)
	if err != nil {
		t.Fatalf("ExistingDataKey: %v", err)
	}

	opened, err := h.ring.OpenValue(t.Context(), dataKeyPlaceOf(dk), dk.Wrapped, sealedPlace(v.Owner, dk.ID), v.Sealed)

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
	active, closeActive := openHeld(t, f.stateDir, dsn, state.OpenPostgres)

	claimA, err := active.ClaimController(t.Context(), "host-a", f.deployment)
	if err != nil {
		t.Fatalf("host A's claim: %v", err)
	}

	if got, err := controllerOf(t, f.configPath, f.deployment, active).open(t, v); err != nil || got != "promoted-value" {
		t.Fatalf("the active controller opened %q, %v", got, err)
	}

	// THE STANDBY, host B: the same deployment, an identity directory of its own, and no
	// key file.
	standbyDir := filepath.Join(t.TempDir(), "standby")
	if _, err := state.AdoptDeploymentID(standbyDir, f.deployment); err != nil {
		t.Fatalf("AdoptDeploymentID: %v", err)
	}

	standbyCfg := pgConfig(t, standbyDir, f.keyPath)

	standby, closeStandby := openHeld(t, standbyDir, dsn, state.OpenPostgresStandby)

	// ONE HANDLE FOR HOST B, kept from its standby's start through its promotion and the
	// import: a ring that read the key file before the import still opens after it, with no
	// restart, and a control plane's ring for each operation reads the file afresh anyway.
	b := controllerOf(t, standbyCfg, f.deployment, standby)

	if _, err := b.open(t, v); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Fatalf("a standby without the keys opened the value: %v", err)
	}

	// `billet check` ON THE STANDBY NAMES THE KEY IT LACKS, and lists none it holds: what an
	// operator compares before retiring the other controller (#1531).
	standbyLoaded, err := config.Load(standbyCfg)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if said := checkSays(t, standbyLoaded, true); !strings.Contains(said, "WARN key "+keyID) ||
		strings.Contains(said, "holds key "+keyID) {
		t.Errorf("check on a standby without the key said:\n%s", said)
	}

	// HOST A GOES: its session ends, and with it the claim.
	closeActive()

	claimB, err := standby.ClaimController(t.Context(), "host-b", f.deployment)
	if err != nil {
		t.Fatalf("host B's promotion: %v", err)
	}

	if claimB.Epoch <= claimA.Epoch {
		t.Fatalf("host B claimed at epoch %d, not after host A's %d", claimB.Epoch, claimA.Epoch)
	}

	// PROMOTED, AND STILL WITHOUT THE KEYS: a promotion carries the ledger and never a key.
	if _, err := b.open(t, v); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Fatalf("a promoted standby without the keys opened the value: %v", err)
	}

	// THE KEYS IMPORTED WHILE IT RUNS, and opened on the very handle that was promoted: a
	// controller missing a key opens what is sealed under it from the moment it is
	// imported, with no restart.
	out, err := runSealingKeys(t, "key", "import", "--config", standbyCfg, "--from", archive)
	if err != nil || !strings.Contains(out, "imported sealing key "+keyID) {
		t.Fatalf("key import on host B: %v\n%s", err, out)
	}

	if got, err := b.open(t, v); err != nil || got != "promoted-value" {
		t.Fatalf("the promoted standby, holding the keys, opened %q, %v", got, err)
	}

	if said := checkSays(t, standbyLoaded, true); !strings.Contains(said, "holds key "+keyID+" (current), fingerprint ") {
		t.Errorf("check on the promoted standby holding the key said:\n%s", said)
	}

	closeStandby()

	// A ROTATION ON THE NEW CONTROLLER re-wraps every data key under a key only it holds:
	// the old controller, now its standby, opens nothing until it imports again, and the
	// rotated key still opens the old value.
	out, err = runSealingKeys(t, "key", "rotate", "--config", standbyCfg, "--by", "bob")
	if err != nil || !strings.Contains(out, "data keys were re-wrapped") {
		t.Fatalf("key rotate on host B: %v\n%s", err, out)
	}

	formerActive, closeFormer := openHeld(t, f.stateDir, dsn, state.OpenPostgresStandby)
	former := controllerOf(t, f.configPath, f.deployment, formerActive)

	if _, err := former.open(t, v); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Fatalf("host A opened a value re-wrapped under a key it never imported: %v", err)
	}

	rotated := exportedKeys(t, standbyCfg)

	if out, err := runSealingKeys(t, "key", "import", "--config", f.configPath, "--from", rotated); err != nil {
		t.Fatalf("key import on host A: %v\n%s", err, out)
	}

	if got, err := former.open(t, v); err != nil || got != "promoted-value" {
		t.Errorf("host A, holding the rotated key, opened %q, %v", got, err)
	}

	closeFormer()
}

// openHeld opens a host's ledger with open, and answers it and a close that runs once,
// whether the test calls it or ends first: a failed assertion leaves no session open, and
// none holding the controller claim, while the schema is dropped.
func openHeld(t *testing.T, stateDir string, dsn state.DSN,
	open func(context.Context, string, state.DSN, ...state.OpenOption) (*state.DB, error),
) (*state.DB, func()) {
	t.Helper()

	db, err := open(t.Context(), stateDir, dsn)
	if err != nil {
		t.Fatalf("open %s's ledger: %v", stateDir, err)
	}

	var once sync.Once

	closeDB := func() {
		once.Do(func() {
			if err := db.Close(); err != nil {
				t.Errorf("close %s's ledger: %v", stateDir, err)
			}
		})
	}

	t.Cleanup(closeDB)

	return db, closeDB
}

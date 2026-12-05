package sealingops

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/state"
)

const keysDeployment = "0123456789abcdef0123456789abcdef"

// keyHostConfig writes a control-plane config over a fresh state directory that
// already holds this deployment's identity, and answers its path and the directory.
func keyHostConfig(t *testing.T, identity string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "server")

	if _, err := state.AdoptDeploymentID(stateDir, keysDeployment); err != nil {
		t.Fatalf("AdoptDeploymentID: %v", err)
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}

	keyPath := filepath.Join(dir, "app.pem")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key),
	}), 0o600); err != nil {
		t.Fatalf("write the App key: %v", err)
	}

	cfgPath := filepath.Join(dir, "billet.yaml")
	body := fmt.Sprintf(`server:
  listen: 127.0.0.1:7717
  state_dir: %s
  max_vcpu: 8
  max_memory: 32GiB
%sgithub:
  org: acme
  app_id: 7
  installation_id: 42
  private_key_path: %s
tiers:
  - label: billet-4vcpu
    provider: docker
    vcpu: 4
    memory: 16GiB
    image: ghcr.io/actions/actions-runner:latest
    trust: untrusted
`, stateDir, identity, keyPath)

	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write the config: %v", err)
	}

	return cfgPath, stateDir
}

// runKeys runs `billet sealing` with args and answers what it printed.
func runKeys(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer

	err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}, args)

	return out.String(), err
}

// sealedValue is a value sealed under an owner's data key, kept by the test as a
// caller of sealing keeps what it seals: the ledger holds the wrapped data key, never
// the value.
type sealedValue struct {
	Owner  string
	Sealed string
}

// testPlace is where the tests' values are sealed for.
func testPlace(owner, dataKeyID string) sealing.ValuePlace {
	return sealing.ValuePlace{Domain: sealing.DomainWorkspaceSecrets, Owner: owner, DataKeyID: dataKeyID,
		Fields: []sealing.Field{{Name: "name", Value: "API_KEY"}}}
}

// sealOne seals value under an owner's data key, made through the ring of the host
// at cfgPath.
func sealOne(t *testing.T, cfgPath, value string) sealedValue {
	t.Helper()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}
	defer closeDB()

	ring := app.SealingRing(t.Context(), cfg, keysDeployment, a)
	owner := "repository:7777"

	dk, err := app.DataKeyFor(t.Context(), a, ring, sealing.DomainWorkspaceSecrets, owner)
	if err != nil {
		t.Fatalf("DataKeyFor: %v", err)
	}

	sealed, err := ring.SealValue(t.Context(), dataKeyPlace(dk), dk.Wrapped, testPlace(owner, dk.ID),
		sealing.NewValue([]byte(value)))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	return sealedValue{Owner: owner, Sealed: sealed}
}

func dataKeyPlace(dk alloc.DataKey) sealing.DataKeyPlace {
	return sealing.DataKeyPlace{Domain: sealing.Domain(dk.Domain), Owner: dk.Owner, DataKeyID: dk.ID, KeyID: dk.KeyID}
}

// openStored opens a sealed value through the host's own ring, reading the owner's
// data key from the host's ledger as a caller opening it would.
func openStored(t *testing.T, cfgPath string, v sealedValue) (string, error) {
	t.Helper()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}
	defer closeDB()

	dk, err := a.ExistingDataKey(t.Context(), string(sealing.DomainWorkspaceSecrets), v.Owner)
	if err != nil {
		t.Fatalf("ExistingDataKey: %v", err)
	}

	opened, err := app.SealingRing(t.Context(), cfg, keysDeployment, a).OpenValue(t.Context(), dataKeyPlace(dk), dk.Wrapped,
		testPlace(v.Owner, dk.ID), v.Sealed)

	return string(opened.Reveal()), err
}

// A LEDGER CARRIED TO ANOTHER HOST WITHOUT ITS KEYS OPENS NO VALUE, and opens every
// one once its key archive is imported there: what a backup restored without the
// key-encryption key and a promoted standby each are (#1024).
func TestALedgerWithoutItsKeysOpensNothingAndAnImportedArchiveOpensEverything(t *testing.T) {
	cfgPath, stateDir := keyHostConfig(t, "")

	out, err := runKeys(t, "key", "init", "--config", cfgPath, "--by", "alice")
	if err != nil || !strings.Contains(out, "Made sealing key") {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	out, err = runKeys(t, "key", "init", "--config", cfgPath)
	if err != nil || !strings.Contains(out, "already") {
		t.Fatalf("a second key init: %v\n%s", err, out)
	}

	// AND IT WROTE NO SECOND KEY FILE, and named the one there: a current key is
	// answered, not raced against.
	current, _, err := sealing.Present(sealing.Dir(stateDir))
	if err != nil || len(current) != 1 {
		t.Fatalf("after two inits the keys' directory holds %v (%v), want the one key", current, err)
	}

	if !strings.Contains(out, "already "+current[0]) {
		t.Errorf("the second init did not name the current key %s:\n%s", current[0], out)
	}

	id := sealOne(t, cfgPath, "the-value")

	if got, err := openStored(t, cfgPath, id); err != nil || got != "the-value" {
		t.Fatalf("the value does not open where it was sealed: %q, %v", got, err)
	}

	archiveParent := filepath.Join(t.TempDir(), "key-archives")

	out, err = runKeys(t, "key", "export", "--config", cfgPath, "--to", archiveParent)
	if err != nil || !strings.Contains(out, "Wrote the key archive") {
		t.Fatalf("key export: %v\n%s", err, out)
	}

	entries, err := os.ReadDir(archiveParent)
	if err != nil || len(entries) != 1 {
		t.Fatalf("the export left %d entries: %v", len(entries), err)
	}

	archive := filepath.Join(archiveParent, entries[0].Name())

	// THE OTHER HOST: the same deployment, the ledger copied as a backup copies it,
	// and no key file.
	otherCfg, otherState := keyHostConfig(t, "")
	snapshotLedger(t, cfgPath, state.LedgerPath(otherState))

	if _, err := openStored(t, otherCfg, id); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Fatalf("the ledger opened a value on a host without its key: %v", err)
	}

	out, err = runKeys(t, "key", "status", "--config", otherCfg)
	if err == nil || !strings.Contains(out, "ABSENT") {
		t.Errorf("status on a host without the key: %v\n%s", err, out)
	}

	// A KEY THE LEDGER NAMES AND THIS HOST LACKS IS NEVER ANSWERED BY MINTING: init
	// refuses, and writes no key file.
	if out, err := runKeys(t, "key", "init", "--config", otherCfg); !errors.Is(err,
		app.ErrSealingKeyNotHeld) {
		t.Errorf("init on a host without the ledger's key: %v\n%s", err, out)
	}

	if current, retired, err := sealing.Present(sealing.Dir(otherState)); err != nil ||
		len(current)+len(retired) != 0 {
		t.Errorf("init on a host without the ledger's key wrote %v %v (%v)", current, retired, err)
	}

	out, err = runKeys(t, "key", "import", "--config", otherCfg, "--from", archive)
	if err != nil || !strings.Contains(out, "imported sealing key") {
		t.Fatalf("key import: %v\n%s", err, out)
	}

	if got, err := openStored(t, otherCfg, id); err != nil || got != "the-value" {
		t.Errorf("after the import the value opened as %q, %v", got, err)
	}

	out, err = runKeys(t, "key", "status", "--config", otherCfg)
	if err != nil || !strings.Contains(out, "held") {
		t.Errorf("status after the import: %v\n%s", err, out)
	}

	// AN EXPORT COPIES: the original host still holds its one key where it was.
	if current, _, err := sealing.Present(sealing.Dir(stateDir)); err != nil || len(current) != 1 {
		t.Errorf("the original host's keys after the export: %v, %v", current, err)
	}
}

// A ROTATION KEEPS EVERY VALUE AND A RETIREMENT MOVES THE OLD KEY ASIDE, never
// deleting it, once the ledger proves it wraps nothing.
func TestARotatedKeyIsRetiredAsideAndTheValueStillOpens(t *testing.T) {
	cfgPath, stateDir := keyHostConfig(t, "")

	if out, err := runKeys(t, "key", "init", "--config", cfgPath); err != nil {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	id := sealOne(t, cfgPath, "kept")

	dir := sealing.Dir(stateDir)

	before, _, err := sealing.Present(dir)
	if err != nil || len(before) != 1 {
		t.Fatalf("before the rotation: %v %v", before, err)
	}

	if out, err := runKeys(t, "key", "rotate", "--config", cfgPath, "--by", "bob"); err != nil ||
		!strings.Contains(out, "1 data keys were re-wrapped") {
		t.Fatalf("key rotate: %v\n%s", err, out)
	}

	if out, err := runKeys(t, "key", "retire", before[0], "--config", cfgPath); err != nil {
		t.Fatalf("key retire: %v\n%s", err, out)
	}

	current, retired, err := sealing.Present(dir)
	if err != nil || len(current) != 1 || len(retired) != 1 || retired[0] != before[0] {
		t.Errorf("after the retirement the keys are %v current and %v retired: %v", current, retired, err)
	}

	if got, err := openStored(t, cfgPath, id); err != nil || got != "kept" {
		t.Errorf("after the rotation the value opened as %q, %v", got, err)
	}

	// THE CURRENT KEY IS NOT RETIRED.
	if out, err := runKeys(t, "key", "retire", current[0], "--config", cfgPath); !errors.Is(err,
		alloc.ErrSealingKeyRefused) || !strings.Contains(err.Error(), "is current") {
		t.Errorf("retiring the current key: %v\n%s", err, out)
	}
}

// STATUS SAYS WHICH WAY A KEY IS NOT HELD: a file holding another key is a wrong key,
// one that cannot be read is unreadable, and neither is ever called absent.
func TestKeyStatusTellsAWrongKeyFromAnUnreadableOne(t *testing.T) {
	cfgPath, stateDir := keyHostConfig(t, "")

	if out, err := runKeys(t, "key", "init", "--config", cfgPath); err != nil {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	current, _, err := sealing.Present(sealing.Dir(stateDir))
	if err != nil || len(current) != 1 {
		t.Fatalf("the keys: %v %v", current, err)
	}

	path := filepath.Join(sealing.Dir(stateDir), sealing.FileName(current[0]))

	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	out, err := runKeys(t, "key", "status", "--config", cfgPath)
	if err == nil || !strings.Contains(out, "UNREADABLE") || strings.Contains(out, "ABSENT") {
		t.Errorf("status of a key file its group can read: %v\n%s", err, out)
	}

	// ANOTHER KEY UNDER THE NAME, written as billet writes one.
	k, err := sealing.NewKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	body, err := sealing.Encode(keysDeployment, current[0], k)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	out, err = runKeys(t, "key", "status", "--config", cfgPath)
	if err == nil || !strings.Contains(out, "WRONG KEY") {
		t.Errorf("status of a file holding another key: %v\n%s", err, out)
	}

	// AND NOTHING IS ROTATED PAST IT.
	if out, err := runKeys(t, "key", "rotate", "--config", cfgPath); !errors.Is(err,
		app.ErrSealingKeyNotHeld) {
		t.Errorf("rotating past a wrong current key: %v\n%s", err, out)
	}
}

// AN EXPORT NEVER LANDS WHERE THE LEDGER'S ARCHIVES OR ITS IDENTITY DIRECTORY ARE.
func TestAKeyExportIsRefusedBesideTheLedger(t *testing.T) {
	cfgPath, stateDir := keyHostConfig(t, "")

	if out, err := runKeys(t, "key", "init", "--config", cfgPath); err != nil {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	// A STAND-IN FOR A DEPLOYMENT ARCHIVE: a directory holding its manifest.
	backups := t.TempDir()
	archive := filepath.Join(backups, "2026-11-30T00-00-00Z")

	if err := os.Mkdir(archive, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.WriteFile(filepath.Join(archive, "manifest.json"), []byte(`{"kind":"billet-deployment-backup",`+
		`"schema":3,"deployment_id":"`+keysDeployment+`","created_at":"2026-11-30T00:00:00Z","files":[]}`),
		0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	for name, to := range map[string]string{
		"inside a deployment archive":        filepath.Join(archive, "keys"),
		"a directory of deployment archives": backups,
		"inside the identity directory":      filepath.Join(stateDir, "keys"),
	} {
		out, err := runKeys(t, "key", "export", "--config", cfgPath, "--to", to)
		if !errors.Is(err, app.ErrKeyArchivePlacement) {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

func TestAnotherDeploymentsKeyArchiveIsRefused(t *testing.T) {
	cfgPath, _ := keyHostConfig(t, "")

	if out, err := runKeys(t, "key", "init", "--config", cfgPath); err != nil {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	foreign := t.TempDir()
	if err := os.WriteFile(filepath.Join(foreign, sealing.ArchiveManifestName), []byte(`{"kind":"`+
		sealing.ArchiveKind+`","schema":1,"deployment":"fedcba9876543210fedcba9876543210",`+
		`"created_at":"2026-11-30T00:00:00Z","keys":[{"id":"`+strings.Repeat("a", 32)+`","sha256":"x","size":1,`+
		`"fingerprint":"`+strings.Repeat("e", 64)+`"}]}`),
		0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if out, err := runKeys(t, "key", "import", "--config", cfgPath, "--from", foreign); !errors.Is(err,
		sealing.ErrNotThisDeployment) {
		t.Errorf("another deployment's archive: %v\n%s", err, out)
	}
}

func TestSecretKeysAreRefusedUnderAnIdentityStore(t *testing.T) {
	cfgPath, _ := keyHostConfig(t, "  identity:\n    backend: aws-ssm\n    aws_ssm:\n      region: us-east-1\n"+
		"      prefix: /billet/test\n")

	// THE STORE HOLDS THE APP KEY, so the config names no file for it.
	body, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	var kept []string

	for _, line := range strings.Split(string(body), "\n") {
		if !strings.Contains(line, "private_key_path") {
			kept = append(kept, line)
		}
	}

	if err := os.WriteFile(cfgPath, []byte(strings.Join(kept, "\n")), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if out, err := runKeys(t, "key", "init", "--config", cfgPath); !errors.Is(err,
		app.ErrSealingKeysNotHere) {
		t.Errorf("key init under the store backend: %v\n%s", err, out)
	}
}

// snapshotLedger copies the ledger of the host at cfgPath to dest, consistently, as
// a backup copies it.
func snapshotLedger(t *testing.T, cfgPath, dest string) {
	t.Helper()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	_, db, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}
	defer closeDB()

	if err := db.SnapshotInto(t.Context(), dest); err != nil {
		t.Fatalf("SnapshotInto: %v", err)
	}
}

// A KEY FILE HOLDING ANOTHER KEY UNDER THE LEDGER'S ID IS USED BY NOTHING: the control
// plane's ring opens no value under it, an export archives nothing, and a rotation
// writes no new key past it.
func TestASwappedKeyFileIsUsedByNothing(t *testing.T) {
	cfgPath, stateDir := keyHostConfig(t, "")

	if out, err := runKeys(t, "key", "init", "--config", cfgPath); err != nil {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	secretID := sealOne(t, cfgPath, "v")

	current, _, err := sealing.Present(sealing.Dir(stateDir))
	if err != nil || len(current) != 1 {
		t.Fatalf("the keys: %v %v", current, err)
	}

	other, err := sealing.NewKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	body, err := sealing.Encode(keysDeployment, current[0], other)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	if err := os.WriteFile(filepath.Join(sealing.Dir(stateDir), sealing.FileName(current[0])), body,
		0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if _, err := openStored(t, cfgPath, secretID); !errors.Is(err, sealing.ErrKeyMismatch) {
		t.Errorf("a value opened through a swapped key file: %v, want ErrKeyMismatch", err)
	}

	to := filepath.Join(t.TempDir(), "keys")

	if out, err := runKeys(t, "key", "export", "--config", cfgPath, "--to", to); !errors.Is(err,
		sealing.ErrKeyMismatch) {
		t.Errorf("an export of a swapped key file: %v\n%s", err, out)
	}

	if _, err := os.Lstat(to); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused export made %s: %v", to, err)
	}

	if out, err := runKeys(t, "key", "rotate", "--config", cfgPath); !errors.Is(err,
		app.ErrSealingKeyNotHeld) {
		t.Errorf("a rotation past a swapped key file: %v\n%s", err, out)
	}

	if after, _, err := sealing.Present(sealing.Dir(stateDir)); err != nil || len(after) != 1 ||
		after[0] != current[0] {
		t.Errorf("a refused rotation left key files %v (%v); want only %s", after, err, current[0])
	}
}

// AN ARCHIVE WHOSE KEY IS NOT THE ONE THE LEDGER FINGERPRINTED IS NOT IMPORTED, though
// it is a whole archive of this deployment's, consistent with itself.
func TestAnImportOfAnotherKeyUnderTheLedgersIDIsRefused(t *testing.T) {
	cfgPath, stateDir := keyHostConfig(t, "")

	if out, err := runKeys(t, "key", "init", "--config", cfgPath); err != nil {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	current, _, err := sealing.Present(sealing.Dir(stateDir))
	if err != nil || len(current) != 1 {
		t.Fatalf("the keys: %v %v", current, err)
	}

	// A FORGED ARCHIVE: another key under the ledger's id, every digest and
	// fingerprint in it its own.
	forger := sealing.Dir(t.TempDir())

	other, err := sealing.NewKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	if err := sealing.Install(durablefile.Installer{}, forger, keysDeployment, current[0], other); err != nil {
		t.Fatalf("install: %v", err)
	}

	forged, _, _, err := sealing.WriteArchive(durablefile.Installer{}, forger, keysDeployment,
		[]sealing.Want{{ID: current[0], Fingerprint: sealing.Fingerprint(keysDeployment, current[0], other),
			Required: true}}, filepath.Join(t.TempDir(), "forged"), time.Now())
	if err != nil {
		t.Fatalf("forge: %v", err)
	}

	if err := os.Remove(filepath.Join(sealing.Dir(stateDir), sealing.FileName(current[0]))); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if out, err := runKeys(t, "key", "import", "--config", cfgPath, "--from", forged); !errors.Is(err,
		sealing.ErrKeyMismatch) {
		t.Errorf("an import of another key under the ledger's id: %v\n%s", err, out)
	}

	if after, retired, err := sealing.Present(sealing.Dir(stateDir)); err != nil ||
		len(after)+len(retired) != 0 {
		t.Errorf("the refused import wrote %v %v (%v)", after, retired, err)
	}
}

// AN EXPORT IS REFUSED INTO A DIRECTORY THAT HOLDS A DEPLOYMENT ARCHIVE, and through a
// link that leads nowhere, which names whatever is made there next.
func TestAKeyExportIsRefusedAboveALedgerArchiveOrThroughADanglingLink(t *testing.T) {
	cfgPath, _ := keyHostConfig(t, "")

	if out, err := runKeys(t, "key", "init", "--config", cfgPath); err != nil {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	above := t.TempDir()
	deep := filepath.Join(above, "2026-11-30")

	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.WriteFile(filepath.Join(deep, "manifest.json"), []byte(`{"kind":"billet-deployment-backup"}`),
		0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	dangling := filepath.Join(t.TempDir(), "keys")
	if err := os.Symlink(filepath.Join(t.TempDir(), "not-yet"), dangling); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	for name, to := range map[string]string{
		"into a directory that holds a deployment archive": above,
		"through a link that leads nowhere":                filepath.Join(dangling, "x"),
	} {
		if out, err := runKeys(t, "key", "export", "--config", cfgPath, "--to", to); !errors.Is(err,
			app.ErrKeyArchivePlacement) {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

// A FIRST KEY IS NEVER MINTED PAST A REGISTRY THAT NAMES KEYS AND NONE CURRENT, and the
// refusal comes before any key file is written.
func TestKeyInitWritesNothingPastARegistryWithNoneCurrent(t *testing.T) {
	cfgPath, stateDir := keyHostConfig(t, "")

	if out, err := runKeys(t, "key", "init", "--config", cfgPath); err != nil {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	_, db, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}

	err = db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sealing_keys SET state = 'previous'`)

		return err
	})

	closeDB()

	if err != nil {
		t.Fatalf("stage: %v", err)
	}

	before, _, err := sealing.Present(sealing.Dir(stateDir))
	if err != nil {
		t.Fatalf("present: %v", err)
	}

	if out, err := runKeys(t, "key", "init", "--config", cfgPath); !errors.Is(err,
		alloc.ErrSealingKeyRefused) {
		t.Errorf("init past keys with none current: %v\n%s", err, out)
	}

	if after, _, err := sealing.Present(sealing.Dir(stateDir)); err != nil || !slices.Equal(after, before) {
		t.Errorf("the refused init left key files %v (%v), not %v", after, err, before)
	}
}

// toIdentityStore rewrites the file-backed config at cfgPath, beside it, as the same
// host under the store identity backend: the same state and identity directory, and
// the App key held in the store.
func toIdentityStore(t *testing.T, cfgPath string) string {
	t.Helper()

	body, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	var kept []string

	for _, line := range strings.Split(string(body), "\n") {
		if strings.Contains(line, "private_key_path") {
			continue
		}

		kept = append(kept, line)

		if strings.HasPrefix(line, "  max_memory:") {
			kept = append(kept, "  identity:", "    backend: aws-ssm", "    aws_ssm:", "      region: us-east-1",
				"      prefix: /billet/test")
		}
	}

	ssm := filepath.Join(filepath.Dir(cfgPath), "billet-ssm.yaml")
	if err := os.WriteFile(ssm, []byte(strings.Join(kept, "\n")), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	return ssm
}

// UNDER THE STORE IDENTITY BACKEND A KEY FILE THE LEDGER STILL NAMES IS NEVER ACTED
// ON: a rotation away from it into KMS, a first key in KMS past it and its retirement
// are each refused before anything changes, its file still matching; and `key status`
// reports each refused without reading one or listing their directory.
func TestAKeyFileIsNeverActedOnUnderAnIdentityStore(t *testing.T) {
	cfgPath, _ := keyHostConfig(t, "")

	if out, err := runKeys(t, "key", "init", "--config", cfgPath, "--by", "test"); err != nil {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	if out, err := runKeys(t, "key", "rotate", "--config", cfgPath, "--by", "test"); err != nil {
		t.Fatalf("key rotate: %v\n%s", err, out)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	registry := func() ([]alloc.SealingKey, []alloc.SealingEvent) {
		t.Helper()

		a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer closeDB()

		keys, err := a.SealingKeys(t.Context())
		if err != nil {
			t.Fatalf("SealingKeys: %v", err)
		}

		events, err := a.SealingEvents(t.Context(), 100)
		if err != nil {
			t.Fatalf("SealingEvents: %v", err)
		}

		return keys, events
	}

	keys, events := registry()
	if len(keys) != 2 || keys[0].State != alloc.SealingKeyPrevious {
		t.Fatalf("the staged registry: %+v", keys)
	}

	ssm := toIdentityStore(t, cfgPath)
	arn := "arn:aws:kms:us-west-2:000000000000:key/1234abcd-12ab-34cd-56ef-1234567890ab"

	for name, args := range map[string][]string{
		"rotate --kms": {"key", "rotate", "--config", ssm, "--kms", arn, "--by", "test"},
		"init --kms":   {"key", "init", "--config", ssm, "--kms", arn, "--by", "test"},
		"retire":       {"key", "retire", keys[0].ID, "--config", ssm, "--by", "test"},
	} {
		if out, err := runKeys(t, args...); !errors.Is(err, app.ErrSealingKeysNotHere) {
			t.Errorf("%s under the store backend: %v, want ErrSealingKeysNotHere\n%s", name, err, out)
		}
	}

	if after, afterEvents := registry(); !slices.EqualFunc(after, keys, func(x, y alloc.SealingKey) bool {
		return x.ID == y.ID && x.State == y.State
	}) || len(afterEvents) != len(events) {
		t.Errorf("a refused act changed the registry or the audit: %+v, %d events against %d", after,
			len(afterEvents), len(events))
	}

	// THE KEY DIRECTORY CANNOT EVEN BE LISTED, and status does not try.
	dir := sealing.Dir(cfg.Server.IdentityDir)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	out, err := runKeys(t, "key", "status", "--config", ssm)
	if err == nil || strings.Count(out, "REFUSED: the store identity backend keeps no key files") != 2 ||
		strings.Contains(out, "could not list") {
		t.Errorf("key status under the store backend: %v\n%s", err, out)
	}
}

// A KEY IN KMS NOT ASKED IS SAID TO BE NOT ASKED, never to answer.
func TestAnUnaskedKeyInKMSIsNotSaidToAnswer(t *testing.T) {
	t.Parallel()

	got := remoteWords(nil, false, true, "arn")
	if !strings.Contains(got, "not asked here") || strings.Contains(got, "answers") {
		t.Errorf("an unasked key in KMS: %q", got)
	}

	if got := remoteWords(nil, true, true, "arn"); !strings.Contains(got, "answers from this host") {
		t.Errorf("an asked key in KMS that answered: %q", got)
	}

	// A KEY NO VALUE WAITS ON IS SAID TO HAVE BEEN PASSED OVER FOR THAT, never as one this
	// host could not ask.
	if got := remoteWords(nil, false, false, "arn"); !strings.Contains(got, "retired and wraps nothing, so not asked") ||
		strings.Contains(got, "answers") || strings.Contains(got, "not asked here") {
		t.Errorf("a retired key in KMS that wraps nothing: %q", got)
	}
}

// KEY STATUS FAILS ON WHAT VALUES WAIT ON AND SAYS WHICH: a key proved unusable, a key
// that could not be checked, a retired key a data key was put back under, and a data
// key under a key the ledger does not register; a previous key that wraps nothing
// fails nothing.
func TestKeyStatusTellsAProvedRefusalFromAnUnaskedKey(t *testing.T) {
	t.Parallel()

	key := func(state alloc.SealingKeyState, wraps int, held error) app.SealingKeyFile {
		return app.SealingKeyFile{Key: alloc.SealingKey{ID: "a", State: state, Provider: alloc.SealingAWSKMS,
			Wraps: wraps, UseKnown: true}, Remote: true, Probed: true, Held: held}
	}

	unusable := fmt.Errorf("%w: disabled", sealing.ErrKeyUnusable)
	denied := errors.New("AccessDeniedException")
	unreadable := errors.New("read sealing-keys/a.key: input/output error")

	for name, c := range map[string]struct {
		keys     []app.SealingKeyFile
		dangling []string
		want     string
	}{
		"a current key KMS refuses": {[]app.SealingKeyFile{key(alloc.SealingKeyCurrent, 0, unusable)}, nil,
			"cannot be opened"},
		"a current key KMS was not asked": {[]app.SealingKeyFile{key(alloc.SealingKeyCurrent, 0, denied)}, nil,
			"is not known"},
		"a current key file that could not be read": {[]app.SealingKeyFile{{Key: alloc.SealingKey{ID: "a",
			State: alloc.SealingKeyCurrent, Provider: alloc.SealingLocal}, Held: unreadable}}, nil, "is not known"},
		"a retired key a data key was put back under": {[]app.SealingKeyFile{key(alloc.SealingKeyRetired, 1,
			unusable)}, nil, "cannot be opened"},
		"a data key under a key the ledger does not register": {nil, []string{"b"}, "does not register"},
		"a previous key wrapping nothing": {[]app.SealingKeyFile{key(alloc.SealingKeyPrevious, 0, unusable)}, nil,
			""},
	} {
		err := keyVerdict(app.SealingKeysReport{Keys: c.keys, Dangling: c.dangling})

		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v, want no failure", name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// AN EXPORT REQUIRES EVERY KEY A DATA KEY STILL NAMES, a retired one included, and
// refuses a ledger whose data keys name a key it does not register.
func TestAnExportRequiresWhatValuesWaitOn(t *testing.T) {
	cfgPath, stateDir := keyHostConfig(t, "")

	if out, err := runKeys(t, "key", "init", "--config", cfgPath, "--by", "test"); err != nil {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	sealOne(t, cfgPath, "v")

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	stage := func(query string) {
		t.Helper()

		_, db, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer closeDB()

		if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), query)

			return err
		}); err != nil {
			t.Fatalf("stage: %v", err)
		}
	}

	current, _, err := sealing.Present(sealing.Dir(stateDir))
	if err != nil || len(current) != 1 {
		t.Fatalf("the keys: %v, %v", current, err)
	}

	stage(`UPDATE sealing_keys SET state = 'retired', retired_at = '2026-12-01T00:00:00Z'`)

	if err := os.Remove(filepath.Join(sealing.Dir(stateDir), sealing.FileName(current[0]))); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if out, err := runKeys(t, "key", "export", "--config", cfgPath, "--to", t.TempDir()); !errors.Is(err,
		sealing.ErrKeyAbsent) {
		t.Errorf("an export without the file of a retired key a data key still names: %v, want ErrKeyAbsent\n%s",
			err, out)
	}

	stage(`INSERT INTO sealing_data_keys (id, domain, owner, key_id, wrapped, created_at) VALUES
		('dddddddddddddddddddddddddddddddd', 'workspace-secrets', 'repository:9', 'ffffffffffffffffffffffffffffffff',
		'x', '2026-12-01T00:00:00Z')`)

	if out, err := runKeys(t, "key", "export", "--config", cfgPath, "--to", t.TempDir()); err == nil ||
		!strings.Contains(err.Error(), "ffffffffffffffffffffffffffffffff") {
		t.Errorf("an export of a ledger with a data key under an unregistered key: %v, want it refused\n%s", err, out)
	}

	if out, err := runKeys(t, "key", "status", "--config", cfgPath); err == nil ||
		!strings.Contains(err.Error(), "does not register (ffffffffffffffffffffffffffffffff)") {
		t.Errorf("key status of a ledger with a data key under an unregistered key: %v, want it failed\n%s", err, out)
	}

	// NOTHING WAITS ON THE RETIRED KEY ONCE NO DATA KEY NAMES IT: nothing to export, and
	// said so, never as a ledger that names no key.
	stage(`DELETE FROM sealing_data_keys`)

	if out, err := runKeys(t, "key", "export", "--config", cfgPath, "--to", t.TempDir()); err != nil ||
		!strings.Contains(out, "No key archive is needed") || !strings.Contains(out, current[0]) {
		t.Errorf("an export of retired key files that wrap nothing and are held by no file: %v\n%s", err, out)
	}
}

// AN EXPORT OF A LEDGER WHOSE KEYS ARE ALL IN KMS NEEDS NO ARCHIVE, and says so: every
// controller uses those keys with its own AWS credentials.
func TestAnExportOfKeysAllInKMSNeedsNoArchive(t *testing.T) {
	cfgPath, _ := keyHostConfig(t, "")

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	_, db, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	err = db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO sealing_keys (id, provider, ref, fingerprint, state,
			created_by, created_at, retired_at) VALUES ('cccccccccccccccccccccccccccccccc', 'aws-kms',
			'arn:aws:kms:us-west-2:000000000000:key/1234abcd', '', 'current', 'test', '2026-12-01T00:00:00Z', '')`)

		return err
	})

	closeDB()

	if err != nil {
		t.Fatalf("stage a key in KMS: %v", err)
	}

	if out, err := runKeys(t, "key", "export", "--config", cfgPath, "--to", t.TempDir()); err != nil ||
		!strings.Contains(out, "every key the ledger names is held in AWS KMS") {
		t.Errorf("an export of a ledger whose keys are all in KMS: %v\n%s", err, out)
	}
}

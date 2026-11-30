package workspaces

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/secretkeys"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/workspacesecret"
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

// runKeys runs `billet workspaces` with args and answers what it printed.
func runKeys(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer

	err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}, args)

	return out.String(), err
}

// sealOne declares a repository's environment variable and seals a value for it
// through the ring of the host at cfgPath.
func sealOne(t *testing.T, cfgPath, value string) string {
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

	s, err := a.DeclareSecret(t.Context(), alloc.DeclareSecretRequest{Scope: workspacesecret.Repository(7777),
		Target: workspacesecret.TargetEnv, Name: "API_KEY", By: "operator test"})
	if err != nil {
		t.Fatalf("DeclareSecret: %v", err)
	}

	if _, err := a.PutSecretValue(t.Context(), s.ID, workspacesecret.NewValue([]byte(value)), "operator test",
		app.SecretKeyRing(cfg, keysDeployment)); err != nil {
		t.Fatalf("PutSecretValue: %v", err)
	}

	return s.ID
}

// openStored opens a host's one sealed value through its own ring, reading the row
// straight from the ledger as a delivery would.
func openStored(t *testing.T, cfgPath, secretID string) (string, error) {
	t.Helper()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, db, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}
	defer closeDB()

	s, err := a.WorkspaceSecret(t.Context(), secretID)
	if err != nil {
		t.Fatalf("WorkspaceSecret: %v", err)
	}

	var keyID, wrapped, dataKeyID, sealed string

	if err := db.View(t.Context(), func(q state.Querier) error {
		return q.QueryRowContext(t.Context(), `SELECT d.key_id, d.wrapped, d.id, s.sealed FROM workspace_secrets s
			JOIN secret_data_keys d ON d.id = s.data_key_id WHERE s.id = $1`, secretID).Scan(&keyID, &wrapped,
			&dataKeyID, &sealed)
	}); err != nil {
		t.Fatalf("read the sealed row: %v", err)
	}

	dk := workspacesecret.DataKeyPlace{DataKeyID: dataKeyID, KeyID: keyID, Scope: s.Scope}

	v, err := app.SecretKeyRing(cfg, keysDeployment).OpenValue(dk, wrapped, workspacesecret.ValuePlace{
		SecretID: s.ID, Scope: s.Scope, Target: s.Target, Name: s.Name, Version: s.Version, DataKeyID: dataKeyID,
	}, sealed)

	return string(v.Reveal()), err
}

// A LEDGER CARRIED TO ANOTHER HOST WITHOUT ITS KEYS OPENS NO VALUE, and opens every
// one once its key archive is imported there: what a backup restored without the
// key-encryption key and a promoted standby each are (#1008).
func TestALedgerWithoutItsKeysOpensNothingAndAnImportedArchiveOpensEverything(t *testing.T) {
	cfgPath, stateDir := keyHostConfig(t, "")

	out, err := runKeys(t, "secrets", "key", "init", "--config", cfgPath, "--by", "alice")
	if err != nil || !strings.Contains(out, "Made secret key") {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	out, err = runKeys(t, "secrets", "key", "init", "--config", cfgPath)
	if err != nil || !strings.Contains(out, "already") {
		t.Fatalf("a second key init: %v\n%s", err, out)
	}

	// AND IT WROTE NO SECOND KEY FILE, and named the one there: a current key is
	// answered, not raced against.
	current, _, err := secretkeys.Present(secretkeys.Dir(stateDir))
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

	out, err = runKeys(t, "secrets", "key", "export", "--config", cfgPath, "--to", archiveParent)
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

	if _, err := openStored(t, otherCfg, id); !errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Fatalf("the ledger opened a value on a host without its key: %v", err)
	}

	out, err = runKeys(t, "secrets", "key", "status", "--config", otherCfg)
	if err == nil || !strings.Contains(out, "ABSENT") {
		t.Errorf("status on a host without the key: %v\n%s", err, out)
	}

	out, err = runKeys(t, "secrets", "key", "import", "--config", otherCfg, "--from", archive)
	if err != nil || !strings.Contains(out, "imported secret key") {
		t.Fatalf("key import: %v\n%s", err, out)
	}

	if got, err := openStored(t, otherCfg, id); err != nil || got != "the-value" {
		t.Errorf("after the import the value opened as %q, %v", got, err)
	}

	out, err = runKeys(t, "secrets", "key", "status", "--config", otherCfg)
	if err != nil || !strings.Contains(out, "held") {
		t.Errorf("status after the import: %v\n%s", err, out)
	}

	// AN EXPORT COPIES: the original host still holds its one key where it was.
	if current, _, err := secretkeys.Present(secretkeys.Dir(stateDir)); err != nil || len(current) != 1 {
		t.Errorf("the original host's keys after the export: %v, %v", current, err)
	}
}

// A ROTATION KEEPS EVERY VALUE AND A RETIREMENT MOVES THE OLD KEY ASIDE, never
// deleting it, once the ledger proves it wraps nothing.
func TestARotatedKeyIsRetiredAsideAndTheValueStillOpens(t *testing.T) {
	cfgPath, stateDir := keyHostConfig(t, "")

	if out, err := runKeys(t, "secrets", "key", "init", "--config", cfgPath); err != nil {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	id := sealOne(t, cfgPath, "kept")

	dir := secretkeys.Dir(stateDir)

	before, _, err := secretkeys.Present(dir)
	if err != nil || len(before) != 1 {
		t.Fatalf("before the rotation: %v %v", before, err)
	}

	if out, err := runKeys(t, "secrets", "key", "rotate", "--config", cfgPath, "--by", "bob"); err != nil ||
		!strings.Contains(out, "1 data keys were re-wrapped") {
		t.Fatalf("key rotate: %v\n%s", err, out)
	}

	if out, err := runKeys(t, "secrets", "key", "retire", before[0], "--config", cfgPath); err != nil {
		t.Fatalf("key retire: %v\n%s", err, out)
	}

	current, retired, err := secretkeys.Present(dir)
	if err != nil || len(current) != 1 || len(retired) != 1 || retired[0] != before[0] {
		t.Errorf("after the retirement the keys are %v current and %v retired: %v", current, retired, err)
	}

	if got, err := openStored(t, cfgPath, id); err != nil || got != "kept" {
		t.Errorf("after the rotation the value opened as %q, %v", got, err)
	}

	// THE CURRENT KEY IS NOT RETIRED.
	if out, err := runKeys(t, "secrets", "key", "retire", current[0], "--config", cfgPath); !errors.Is(err,
		alloc.ErrSecretKeyRefused) {
		t.Errorf("retiring the current key: %v\n%s", err, out)
	}
}

func TestAnotherDeploymentsKeyArchiveIsRefused(t *testing.T) {
	cfgPath, _ := keyHostConfig(t, "")

	if out, err := runKeys(t, "secrets", "key", "init", "--config", cfgPath); err != nil {
		t.Fatalf("key init: %v\n%s", err, out)
	}

	foreign := t.TempDir()
	if err := os.WriteFile(filepath.Join(foreign, secretkeys.ArchiveManifestName), []byte(`{"kind":"`+
		secretkeys.ArchiveKind+`","schema":1,"deployment":"fedcba9876543210fedcba9876543210",`+
		`"created_at":"2026-11-30T00:00:00Z","keys":[{"id":"`+strings.Repeat("a", 32)+`","sha256":"x","size":1}]}`),
		0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if out, err := runKeys(t, "secrets", "key", "import", "--config", cfgPath, "--from", foreign); !errors.Is(err,
		secretkeys.ErrNotThisDeployment) {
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

	if out, err := runKeys(t, "secrets", "key", "init", "--config", cfgPath); !errors.Is(err,
		app.ErrSecretKeysNotHere) {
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

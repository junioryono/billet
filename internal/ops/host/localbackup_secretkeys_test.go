package host

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deployarchive"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/secretkeys"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/workspacesecret"
)

// sealedSecret makes the fixture's first workspace secret key, as `billet workspaces
// secrets key init` does, and seals one value under it: the key file's id, and the
// secret's.
func sealedSecret(t *testing.T, f backupFixture, value string) (string, string) {
	t.Helper()

	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}
	defer closeDB()

	keyID, minted, _, err := app.MintSecretKey(t.Context(), a, f.stateDir, f.deployment, "operator test")
	if err != nil || !minted {
		t.Fatalf("MintSecretKey = %s, %v, %v", keyID, minted, err)
	}

	s, err := a.DeclareSecret(t.Context(), alloc.DeclareSecretRequest{Scope: workspacesecret.Repository(7777),
		Target: workspacesecret.TargetFile, Name: "api/.env", By: "operator test"})
	if err != nil {
		t.Fatalf("DeclareSecret: %v", err)
	}

	if _, err := a.PutSecretValue(t.Context(), s.ID, workspacesecret.NewValue([]byte(value)), "operator test",
		app.SecretKeyRing(t.Context(), cfg, f.deployment, a)); err != nil {
		t.Fatalf("PutSecretValue: %v", err)
	}

	return keyID, s.ID
}

// openedOn opens the one sealed value on the host whose config is cfgPath, through
// that host's own key files, reading the row from its ledger as a delivery would.
func openedOn(t *testing.T, cfgPath, deployment, secretID string) (string, error) {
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

	v, err := app.SecretKeyRing(t.Context(), cfg, deployment, a).OpenValue(
		workspacesecret.DataKeyPlace{DataKeyID: dataKeyID, KeyID: keyID, Scope: s.Scope}, wrapped,
		workspacesecret.ValuePlace{SecretID: s.ID, Scope: s.Scope, Target: s.Target, Name: s.Name,
			Version: s.Version, DataKeyID: dataKeyID}, sealed)

	return string(v.Reveal()), err
}

// THE LEDGER'S ARCHIVE CARRIES NO KEY, and the keys go to an archive of their own
// beside it (#1008).
func TestABackupWritesTheSecretKeysApartFromTheLedger(t *testing.T) {
	f := newBackupFixture(t, true)
	keyID, _ := sealedSecret(t, f, "JWT_SECRET_KEY=x\n")

	dest := filepath.Join(t.TempDir(), "backup")
	keysTo := filepath.Join(t.TempDir(), "secret-key-backups")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
		"--no-upload", "--secret-keys-to", keysTo}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	if _, err := deployarchive.Open(t.Context(), dest); err != nil {
		t.Fatalf("the ledger's archive does not open: %v", err)
	}

	// NOTHING IN THE LEDGER'S ARCHIVE IS A KEY FILE, or the keys' directory, by name or
	// by content: the key's hexadecimal is in no member, whatever its name.
	keyFile, err := os.ReadFile(filepath.Join(secretkeys.Dir(f.stateDir), secretkeys.FileName(keyID)))
	if err != nil {
		t.Fatalf("read the key file: %v", err)
	}

	keyHex := strings.Split(string(keyFile), "\n")[3]

	if err := filepath.WalkDir(dest, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.Name() == secretkeys.FileName(keyID) || d.Name() == secretkeys.DirName {
			t.Errorf("the ledger's archive holds %s", p)
		}

		if d.Type().IsRegular() {
			body, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}

			if bytes.Contains(body, []byte(keyHex)) {
				t.Errorf("the ledger's archive member %s carries the key", p)
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("walk: %v", err)
	}

	entries, err := os.ReadDir(keysTo)
	if err != nil || len(entries) != 1 {
		t.Fatalf("the key archives: %d, %v", len(entries), err)
	}

	a, err := secretkeys.ReadArchive(filepath.Join(keysTo, entries[0].Name()), f.deployment)
	if err != nil || len(a.Manifest.Keys) != 1 || a.Manifest.Keys[0].ID != keyID {
		t.Errorf("the key archive holds %+v, %v; want key %s", a.Manifest, err, keyID)
	}
}

// A LEDGER THAT NAMES A KEY, BACKED UP WITH NOWHERE FOR THE KEY, FAILS: after its
// archive is written, so the ledger is still safe, and naming the flag.
func TestABackupOfALedgerNamingKeysFailsWithoutSomewhereForThem(t *testing.T) {
	f := newBackupFixture(t, true)
	sealedSecret(t, f, "v")

	dest := filepath.Join(t.TempDir(), "backup")

	err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest, "--no-upload"})
	if err == nil || !strings.Contains(err.Error(), "--secret-keys-to") {
		t.Fatalf("a backup with no place for the keys: %v, want a failure naming --secret-keys-to", err)
	}

	if _, err := deployarchive.Open(t.Context(), dest); err != nil {
		t.Errorf("the ledger's archive was not written whole first: %v", err)
	}
}

func TestABackupRefusesToPutTheKeysInsideTheLedgersArchive(t *testing.T) {
	f := newBackupFixture(t, true)
	sealedSecret(t, f, "v")

	backups := t.TempDir()
	dest := filepath.Join(backups, "backup")

	// INSIDE THE LEDGER'S ARCHIVE, HOLDING IT, THROUGH A LINK TO IT, OR IN THE IDENTITY
	// DIRECTORY: a copy of either would carry the keys with the ledger.
	linked := filepath.Join(t.TempDir(), "link-to-backups")
	if err := os.Symlink(backups, linked); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	for _, refused := range []string{dest, filepath.Join(dest, "keys"), backups, filepath.Join(linked, "backup", "k"),
		filepath.Join(f.stateDir, "keys")} {
		err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
			"--no-upload", "--secret-keys-to", refused})
		if !errors.Is(err, app.ErrKeyArchivePlacement) {
			t.Errorf("--secret-keys-to %s: %v, want the refusal", refused, err)
		}

		if _, err := os.Lstat(dest); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a refused backup wrote %s: %v", dest, err)
		}
	}

	// A DIRECTORY WHOSE NAME BEGINS WITH TWO DOTS IS NOT A PARENT: one beside the
	// ledger's collection, not in it, is accepted.
	beside, err := secretKeysDestination(filepath.Join(filepath.Dir(dest), "..", "..keys"), dest, f.stateDir)
	if err != nil || beside == "" {
		t.Errorf("a directory beside the ledger's collection was refused: %q, %v", beside, err)
	}
}

// THE PACKAGED BACKUP UNIT ARCHIVES THE KEYS WHERE ITS SANDBOX LETS IT WRITE: its
// ExecStart names --secret-keys-to as the directory the unit's paths declare, and its
// StateDirectory creates that directory.
func TestThePackagedBackupUnitArchivesTheKeysApart(t *testing.T) {
	unit, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "billet-backup.service"))
	if err != nil {
		t.Fatalf("read the unit: %v", err)
	}

	for _, want := range []string{
		"--secret-keys-to " + localSecretKeyBackupDir + "'",
		"StateDirectory=billet/backups billet/" + filepath.Base(localSecretKeyBackupDir) + "\n",
	} {
		if !strings.Contains(string(unit), want) {
			t.Errorf("the packaged backup unit does not say %q", want)
		}
	}
}

// A KEY ARCHIVE OLDER THAN A ROTATION COMPLETES THE RESTORE AND SAYS WHICH KEY IS
// STILL MISSING: the restore is never reported failed for it, and never silently whole.
func TestARestoreWithAnOlderKeyArchiveNamesTheKeyItLacks(t *testing.T) {
	stubLifecycleLock(t)

	src := newBackupFixture(t, true)
	sealedSecret(t, src, "v")

	keysTo := filepath.Join(t.TempDir(), "secret-key-backups")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out",
		filepath.Join(t.TempDir(), "first"), "--no-upload", "--secret-keys-to", keysTo}); err != nil {
		t.Fatalf("the first backup: %v", err)
	}

	entries, err := os.ReadDir(keysTo)
	if err != nil || len(entries) != 1 {
		t.Fatalf("the key archives: %d, %v", len(entries), err)
	}

	olderKeys := filepath.Join(keysTo, entries[0].Name())

	// A ROTATION AFTER THE KEY ARCHIVE, then the ledger backed up again.
	cfg, err := config.Load(src.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}

	newKey, _, _, err := app.RotateSecretKey(t.Context(), a, app.SecretKeyRing(t.Context(), cfg, src.deployment, a),
		src.stateDir, "operator test")

	closeDB()

	if err != nil {
		t.Fatalf("RotateSecretKey: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "second")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out", dest,
		"--no-upload", "--secret-keys-to", filepath.Join(t.TempDir(), "elsewhere")}); err != nil {
		t.Fatalf("the second backup: %v", err)
	}

	tgt := newBackupFixture(t, false)
	clearAppKey(t, tgt)

	var restoreErr error

	out := capture(t, func() {
		restoreErr = cmdLocalRestore(t.Context(), processEnv(),
			[]string{"--config", tgt.configPath, "--from", dest, "--old-controller-fenced", "--secret-keys", olderKeys})
	})

	if restoreErr != nil {
		t.Fatalf("a restore given an older key archive failed: %v\n%s", restoreErr, out)
	}

	if !strings.Contains(out, "names key "+newKey) || !strings.Contains(out, "WARN") {
		t.Errorf("the restore did not name the rotated key it lacks:\n%s", out)
	}
}

// A BACKUP RESTORED WITHOUT THE KEY-ENCRYPTION KEY OPENS NO VALUE, and restored with
// its key archive opens every one (#1008's done-when).
func TestARestoredLedgerOpensItsValuesOnlyWithItsKeyArchive(t *testing.T) {
	stubLifecycleLock(t)

	src := newBackupFixture(t, true)
	_, secretID := sealedSecret(t, src, "JWT_SECRET_KEY=restored\n")

	dest := filepath.Join(t.TempDir(), "backup")
	keysTo := filepath.Join(t.TempDir(), "secret-key-backups")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out", dest,
		"--no-upload", "--secret-keys-to", keysTo}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	entries, err := os.ReadDir(keysTo)
	if err != nil || len(entries) != 1 {
		t.Fatalf("the key archives: %d, %v", len(entries), err)
	}

	keyArchive := filepath.Join(keysTo, entries[0].Name())

	without := newBackupFixture(t, false)
	clearAppKey(t, without)

	if err := cmdLocalRestore(t.Context(), processEnv(), []string{"--config", without.configPath, "--from", dest,
		"--old-controller-fenced"}); err != nil {
		t.Fatalf("restore without the keys: %v", err)
	}

	if got, err := openedOn(t, without.configPath, src.deployment, secretID); !errors.Is(err, secretkeys.ErrKeyAbsent) {
		t.Errorf("a ledger restored without its keys opened %q (%v)", got, err)
	}

	with := newBackupFixture(t, false)
	clearAppKey(t, with)

	if err := cmdLocalRestore(t.Context(), processEnv(), []string{"--config", with.configPath, "--from", dest,
		"--old-controller-fenced", "--secret-keys", keyArchive}); err != nil {
		t.Fatalf("restore with the keys: %v", err)
	}

	if got, err := openedOn(t, with.configPath, src.deployment, secretID); err != nil ||
		got != "JWT_SECRET_KEY=restored\n" {
		t.Errorf("a ledger restored with its keys opened %q, %v", got, err)
	}
}

// ANOTHER DEPLOYMENT'S KEY ARCHIVE REFUSES THE RESTORE BEFORE ANYTHING IS INSTALLED.
func TestARestoreGivenAnotherDeploymentsKeysInstallsNothing(t *testing.T) {
	stubLifecycleLock(t)

	src := newBackupFixture(t, true)
	sealedSecret(t, src, "v")

	other := newBackupFixture(t, true)
	sealedSecret(t, other, "v")

	dest := filepath.Join(t.TempDir(), "backup")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out", dest,
		"--no-upload", "--secret-keys-to", filepath.Join(t.TempDir(), "k")}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	otherKeys := filepath.Join(t.TempDir(), "other-keys")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", other.configPath, "--out",
		filepath.Join(t.TempDir(), "b"), "--no-upload", "--secret-keys-to", otherKeys}); err != nil {
		t.Fatalf("billet local backup of the other deployment: %v", err)
	}

	entries, err := os.ReadDir(otherKeys)
	if err != nil || len(entries) != 1 {
		t.Fatalf("the other key archives: %d, %v", len(entries), err)
	}

	tgt := newBackupFixture(t, false)
	clearAppKey(t, tgt)

	err = cmdLocalRestore(t.Context(), processEnv(), []string{"--config", tgt.configPath, "--from", dest,
		"--old-controller-fenced", "--secret-keys", filepath.Join(otherKeys, entries[0].Name())})
	if !errors.Is(err, secretkeys.ErrNotThisDeployment) {
		t.Fatalf("a restore given another deployment's keys: %v, want ErrNotThisDeployment", err)
	}

	if _, found, err := state.PeekDeploymentID(tgt.stateDir); err != nil || found {
		t.Errorf("the refused restore installed the deployment anyway (found %v, %v)", found, err)
	}
}

// BILLET CHECK SAYS WHETHER THIS HOST HOLDS EVERY KEY ITS LEDGER NAMES, and names one
// it lacks: the state a promoted standby or a restore without its keys is in.
func TestCheckNamesASecretKeyThisHostLacks(t *testing.T) {
	f := newBackupFixture(t, true)
	keyID, _ := sealedSecret(t, f, "v")

	check := func() string {
		t.Helper()

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()

		return capture(t, func() {
			stubGitHubUnverifiable(t)
			// CHECK MAY FAIL ON WHAT THIS FIXTURE LACKS (GitHub); what it printed is the subject.
			if err := Check(ctx, processEnv(), []string{"--config", f.configPath}); err != nil {
				t.Logf("billet check: %v", err)
			}
		})
	}

	if out := check(); !strings.Contains(out, "holds every one of the ledger's 1 workspace secret keys") {
		t.Errorf("check does not say the one key is held:\n%s", out)
	}

	keyPath := filepath.Join(secretkeys.Dir(f.stateDir), secretkeys.FileName(keyID))
	if err := os.Rename(keyPath, filepath.Join(t.TempDir(), "moved")); err != nil {
		t.Fatalf("move the key away: %v", err)
	}

	if out := check(); !strings.Contains(out, "WARN key "+keyID) || !strings.Contains(out, "is absent here") {
		t.Errorf("check does not name the key this host lacks:\n%s", out)
	}
}

// A RECOVERY PUTS THE LEDGER BACK OVER ITSELF AND LEAVES THE KEYS WHERE THEY ARE: they
// are not the archive's to replace, and the recovered ledger's values open under them.
func TestRecoverLeavesTheSecretKeysAlone(t *testing.T) {
	stubLifecycleLock(t)

	f := newBackupFixture(t, true)
	keyID, secretID := sealedSecret(t, f, "kept-through-recovery")

	keyPath := filepath.Join(secretkeys.Dir(f.stateDir), secretkeys.FileName(keyID))

	before, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read the key file: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "backup")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
		"--no-upload", "--secret-keys-to", filepath.Join(t.TempDir(), "k")}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	lease := populateLedger(t, f)
	releaseEverything(t, f, lease)

	if err := cmdLocalRecover(t.Context(), processEnv(), []string{
		"--config", f.configPath, "--from", dest, "--old-controller-fenced",
	}); err != nil {
		t.Fatalf("billet local recover: %v", err)
	}

	after, err := os.ReadFile(keyPath)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the recovery changed or removed the key file (%v)", err)
	}

	if got, err := openedOn(t, f.configPath, f.deployment, secretID); err != nil || got != "kept-through-recovery" {
		t.Errorf("the recovered ledger's value opened as %q, %v", got, err)
	}
}

// BILLET CHECK TELLS A KEY FILE HOLDING ANOTHER KEY FROM AN ABSENT ONE, and a lost
// retired key, which wraps nothing, is no warning.
func TestCheckTellsAWrongKeyAndALostRetiredOne(t *testing.T) {
	f := newBackupFixture(t, true)
	keyID, _ := sealedSecret(t, f, "v")

	check := func() string {
		t.Helper()

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()

		return capture(t, func() {
			stubGitHubUnverifiable(t)

			if err := Check(ctx, processEnv(), []string{"--config", f.configPath}); err != nil {
				t.Logf("billet check: %v", err)
			}
		})
	}

	keyPath := filepath.Join(secretkeys.Dir(f.stateDir), secretkeys.FileName(keyID))

	original, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	other, err := secretkeys.NewKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	body, err := secretkeys.Encode(f.deployment, keyID, other)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	if err := os.WriteFile(keyPath, body, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if out := check(); !strings.Contains(out, "WARN key "+keyID) ||
		!strings.Contains(out, "not the key the ledger recorded") {
		t.Errorf("check does not name a key file holding another key:\n%s", out)
	}

	if err := os.WriteFile(keyPath, original, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	// THE KEY ROTATED AWAY AND RETIRED, then its file lost.
	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}

	_, _, _, rerr := app.RotateSecretKey(t.Context(), a, app.SecretKeyRing(t.Context(), cfg, f.deployment, a),
		f.stateDir, "operator test")
	_, terr := app.RetireSecretKey(t.Context(), a, f.stateDir, f.deployment, keyID, "operator test")

	closeDB()

	if rerr != nil || terr != nil {
		t.Fatalf("rotate %v, retire %v", rerr, terr)
	}

	if err := os.Remove(filepath.Join(secretkeys.Dir(f.stateDir), secretkeys.RetiredName,
		secretkeys.FileName(keyID))); err != nil {
		t.Fatalf("remove: %v", err)
	}

	out := check()
	if !strings.Contains(out, "retired key "+keyID+" is absent here; it wraps nothing") {
		t.Errorf("check does not report the lost retired key as nothing to wait on:\n%s", out)
	}

	if strings.Contains(out, "WARN key "+keyID) {
		t.Errorf("check warns of a lost retired key:\n%s", out)
	}
}

// A RESTORE WHOSE KEY IMPORT IS REFUSED IS STILL A COMPLETE RESTORE: it says what was
// not imported and why, and returns no failure, because a failed restore's remedy
// removes what it installed.
func TestARestoreWhoseKeyImportIsRefusedCompletesAndSaysSo(t *testing.T) {
	stubLifecycleLock(t)

	src := newBackupFixture(t, true)
	keyID, _ := sealedSecret(t, src, "v")

	dest := filepath.Join(t.TempDir(), "backup")
	keysTo := filepath.Join(t.TempDir(), "secret-key-backups")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out", dest,
		"--no-upload", "--secret-keys-to", keysTo}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	entries, err := os.ReadDir(keysTo)
	if err != nil || len(entries) != 1 {
		t.Fatalf("the key archives: %d, %v", len(entries), err)
	}

	tgt := newBackupFixture(t, false)
	clearAppKey(t, tgt)

	// ANOTHER KEY ALREADY ON THE TARGET UNDER THE ARCHIVED ID: the import refuses it,
	// and replaces nothing.
	other, err := secretkeys.NewKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	if err := secretkeys.Install(durablefile.Installer{}, secretkeys.Dir(tgt.stateDir), src.deployment, keyID,
		other); err != nil {
		t.Fatalf("install: %v", err)
	}

	var restoreErr error

	out := capture(t, func() {
		restoreErr = cmdLocalRestore(t.Context(), processEnv(), []string{"--config", tgt.configPath, "--from", dest,
			"--old-controller-fenced", "--secret-keys", filepath.Join(keysTo, entries[0].Name())})
	})

	if restoreErr != nil {
		t.Fatalf("a restore whose key import was refused failed: %v\n%s", restoreErr, out)
	}

	if !strings.Contains(out, "were not all imported") || !strings.Contains(out, "names key "+keyID) {
		t.Errorf("the restore did not say the import was refused and which key it lacks:\n%s", out)
	}

	if _, found, err := state.PeekDeploymentID(tgt.stateDir); err != nil || !found {
		t.Errorf("the restored deployment is not installed (found %v, %v)", found, err)
	}
}

// A LEDGER'S ARCHIVE NEVER LANDS AMONG KEY ARCHIVES, and a key archive never follows a
// link that leads nowhere, nor lands beside the ledger's archive in a directory a copy
// of which carries both.
func TestABackupKeepsTheTwoKindsOfArchiveApartEitherWay(t *testing.T) {
	f := newBackupFixture(t, true)
	sealedSecret(t, f, "v")

	keysTo := filepath.Join(t.TempDir(), "secret-key-backups")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out",
		filepath.Join(t.TempDir(), "first"), "--no-upload", "--secret-keys-to", keysTo}); err != nil {
		t.Fatalf("the first backup: %v", err)
	}

	// THE LEDGER'S ARCHIVE AMONG THE KEY ARCHIVES.
	among := filepath.Join(keysTo, "ledger")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", among,
		"--no-upload", "--secret-keys-to", filepath.Join(t.TempDir(), "k")}); !errors.Is(err,
		app.ErrKeyArchivePlacement) {
		t.Errorf("a ledger archive among key archives: %v, want ErrKeyArchivePlacement", err)
	}

	if _, err := os.Lstat(among); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused backup wrote %s: %v", among, err)
	}

	// A LINK THAT LEADS TO WHERE THE LEDGER'S ARCHIVE IS ABOUT TO BE MADE.
	dest := filepath.Join(t.TempDir(), "backup")
	link := filepath.Join(t.TempDir(), "keys-link")

	if err := os.Symlink(dest, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
		"--no-upload", "--secret-keys-to", filepath.Join(link, "keys")}); !errors.Is(err,
		app.ErrKeyArchivePlacement) {
		t.Errorf("keys through a link to the ledger's archive-to-be: %v, want ErrKeyArchivePlacement", err)
	}

	if _, err := os.Lstat(dest); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused backup wrote %s: %v", dest, err)
	}

	// SIBLINGS IN ONE DIRECTORY: the keys would be in the ledger's collection, and
	// both are refused before either is written.
	shared := t.TempDir()
	ledgerOut := filepath.Join(shared, "ledger")
	keysBeside := filepath.Join(shared, "keys")

	err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", ledgerOut,
		"--no-upload", "--secret-keys-to", keysBeside})
	if !errors.Is(err, app.ErrKeyArchivePlacement) {
		t.Errorf("keys beside the ledger's archive in one directory: %v, want ErrKeyArchivePlacement", err)
	}

	for _, refused := range []string{ledgerOut, keysBeside} {
		if _, err := os.Lstat(refused); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the refused backup wrote %s: %v", refused, err)
		}
	}

	// A KEY ARCHIVE AN EARLIER EXPORT LEFT IN THE LEDGER'S COLLECTION refuses the
	// ledger's archive before it is written there.
	collection := filepath.Join(t.TempDir(), "collection")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out",
		filepath.Join(t.TempDir(), "elsewhere"), "--no-upload", "--secret-keys-to", collection}); err != nil {
		t.Fatalf("a backup with its keys where an export might put them: %v", err)
	}

	late := filepath.Join(collection, "2026-11-30")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", late,
		"--no-upload", "--secret-keys-to", filepath.Join(t.TempDir(), "k")}); !errors.Is(err,
		app.ErrKeyArchivePlacement) {
		t.Errorf("a ledger archive into a collection holding a key archive: %v", err)
	}

	if _, err := os.Lstat(late); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused backup wrote %s: %v", late, err)
	}
}

// THE PACKAGED LAYOUT IS NEVER REFUSED: night after night, the ledger's archives in
// one collection and the keys' in another, both under the directory that holds the
// identity directory, and a ledger archive fetched beside the identity directory by
// `local restore --from-backup` among them.
func TestThePackagedLayoutBacksUpNightAfterNight(t *testing.T) {
	f := newBackupFixture(t, true)
	sealedSecret(t, f, "v")

	root := filepath.Dir(f.stateDir)
	backups := filepath.Join(root, "backups")
	keys := filepath.Join(root, "secret-key-backups")

	oldBackups, oldKeys := localBackupDir, localSecretKeyBackupDir
	localBackupDir, localSecretKeyBackupDir = backups, keys

	t.Cleanup(func() { localBackupDir, localSecretKeyBackupDir = oldBackups, oldKeys })

	for _, night := range []string{"2026-11-29", "2026-11-30"} {
		if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out",
			filepath.Join(backups, night), "--no-upload", "--secret-keys-to", keys}); err != nil {
			t.Fatalf("the packaged backup of %s: %v", night, err)
		}
	}

	if err := os.Rename(filepath.Join(backups, "2026-11-29"), filepath.Join(root, "billet-backup-fetched")); err != nil {
		t.Fatalf("stand in for a fetched archive: %v", err)
	}

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out",
		filepath.Join(backups, "2026-12-01"), "--no-upload", "--secret-keys-to", keys}); err != nil {
		t.Errorf("the packaged backup beside a fetched archive: %v", err)
	}

	// A LEDGER'S ARCHIVE INSIDE THE PACKAGED KEY COLLECTION is refused though no key
	// archive is there to find: the collection is the key archives' by name.
	empty := filepath.Join(t.TempDir(), "secret-key-backups")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	localSecretKeyBackupDir = empty

	into := filepath.Join(empty, "ledger")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", into,
		"--no-upload", "--secret-keys-to", keys}); !errors.Is(err, app.ErrKeyArchivePlacement) {
		t.Errorf("a ledger archive inside the packaged key collection: %v, want ErrKeyArchivePlacement", err)
	}

	if _, err := os.Lstat(into); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused backup wrote %s: %v", into, err)
	}
}

// A RESTORE INSTALLS ONLY THE KEYS THE RESTORED LEDGER FINGERPRINTED: a key archive of
// this deployment's, consistent with itself, that holds another key under the
// ledger's id is refused at the import, and the restore says which key it still lacks.
func TestARestoreInstallsOnlyTheKeysTheRestoredLedgerRecorded(t *testing.T) {
	stubLifecycleLock(t)

	src := newBackupFixture(t, true)
	keyID, _ := sealedSecret(t, src, "v")

	dest := filepath.Join(t.TempDir(), "backup")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out", dest,
		"--no-upload", "--secret-keys-to", filepath.Join(t.TempDir(), "k")}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	forger := secretkeys.Dir(t.TempDir())

	other, err := secretkeys.NewKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	if err := secretkeys.Install(durablefile.Installer{}, forger, src.deployment, keyID, other); err != nil {
		t.Fatalf("install: %v", err)
	}

	forged, _, _, err := secretkeys.WriteArchive(durablefile.Installer{}, forger, src.deployment,
		[]secretkeys.Want{{ID: keyID, Fingerprint: secretkeys.Fingerprint(src.deployment, keyID, other),
			Required: true}}, filepath.Join(t.TempDir(), "forged"), time.Now())
	if err != nil {
		t.Fatalf("forge: %v", err)
	}

	tgt := newBackupFixture(t, false)
	clearAppKey(t, tgt)

	var restoreErr error

	out := capture(t, func() {
		restoreErr = cmdLocalRestore(t.Context(), processEnv(), []string{"--config", tgt.configPath, "--from", dest,
			"--old-controller-fenced", "--secret-keys", forged})
	})

	if restoreErr != nil {
		t.Fatalf("a restore given a forged key archive failed: %v\n%s", restoreErr, out)
	}

	if !strings.Contains(out, "is not the key this ledger names") || !strings.Contains(out, "names key "+keyID) {
		t.Errorf("the restore did not refuse the forged key and name the one it lacks:\n%s", out)
	}

	if current, retired, err := secretkeys.Present(secretkeys.Dir(tgt.stateDir)); err != nil ||
		len(current)+len(retired) != 0 {
		t.Errorf("the restore installed %v %v from a forged archive (%v)", current, retired, err)
	}
}

// A RESTORE READS THE RESTORED LEDGER'S KEYS WITHOUT CHANGING IT: the ledger the
// control plane first starts on is, byte for byte, the one the archive carried, keys
// imported or not.
func TestARestoreLeavesTheRestoredLedgerAsTheArchiveCarriedIt(t *testing.T) {
	stubLifecycleLock(t)

	src := newBackupFixture(t, true)
	sealedSecret(t, src, "v")

	dest := filepath.Join(t.TempDir(), "backup")
	keysTo := filepath.Join(t.TempDir(), "secret-key-backups")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out", dest,
		"--no-upload", "--secret-keys-to", keysTo}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	// THE ARCHIVE IS STILL WHOLE after its keys were read from the copy in it: the
	// read made no file beside the ledger.
	if _, err := deployarchive.Open(t.Context(), dest); err != nil {
		t.Fatalf("the ledger's archive does not verify after its keys were read from it: %v", err)
	}

	for _, sidecar := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(filepath.Join(dest, filepath.FromSlash(deployarchive.EntryLedger)) + sidecar); err == nil {
			t.Errorf("reading the archived ledger's keys left %s beside it", sidecar)
		}
	}

	archived, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(deployarchive.EntryLedger)))
	if err != nil {
		t.Fatalf("read the archived ledger: %v", err)
	}

	entries, err := os.ReadDir(keysTo)
	if err != nil || len(entries) != 1 {
		t.Fatalf("the key archives: %d, %v", len(entries), err)
	}

	tgt := newBackupFixture(t, false)
	clearAppKey(t, tgt)

	if err := cmdLocalRestore(t.Context(), processEnv(), []string{"--config", tgt.configPath, "--from", dest,
		"--old-controller-fenced", "--secret-keys", filepath.Join(keysTo, entries[0].Name())}); err != nil {
		t.Fatalf("billet local restore: %v", err)
	}

	restored, err := os.ReadFile(state.LedgerPath(tgt.stateDir))
	if err != nil {
		t.Fatalf("read the restored ledger: %v", err)
	}

	// AND NO FILE BESIDE IT: a sidecar the peek made would be root's on a packaged
	// host, and the service account could not open its own ledger.
	for _, sidecar := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(state.LedgerPath(tgt.stateDir) + sidecar); err == nil {
			t.Errorf("reading the restored ledger's keys left %s beside it", sidecar)
		}
	}

	if !bytes.Equal(restored, archived) {
		t.Error("the restore changed the restored ledger after putting it back: the control plane would not start " +
			"on the ledger the archive carried")
	}
}

// A BACKUP IS NEVER STOPPED BY WHAT ITS COLLECTION HOLDS THAT IT CANNOT READ: a
// deployment that never made a key is backed up exactly as before, whatever lies
// beside its archive, and one that has keys is not stopped by a sibling the placement
// look cannot read, an archive an operator once wrote as root for one.
func TestABackupIsNeverStoppedByWhatItCannotReadBesideIt(t *testing.T) {
	collection := t.TempDir()

	for _, name := range []string{"unreadable", "not-json", "closed"} {
		if err := os.Mkdir(filepath.Join(collection, name), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}

	if err := os.WriteFile(filepath.Join(collection, "unreadable", "manifest.json"),
		[]byte(`{"kind":"billet-secret-keys"}`), 0o000); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := os.WriteFile(filepath.Join(collection, "not-json", "manifest.json"), []byte("{"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := os.Chmod(filepath.Join(collection, "closed"), 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(filepath.Join(collection, "closed"), 0o700); err != nil {
			t.Errorf("restore the directory's mode: %v", err)
		}
	})

	// A DEPLOYMENT THAT NEVER MADE A KEY, beside a key archive it could read and a
	// link that leads nowhere: no placement is asked of it at all.
	keyless := newBackupFixture(t, true)

	if err := os.MkdirAll(filepath.Join(collection, "secret-keys-0123"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.WriteFile(filepath.Join(collection, "secret-keys-0123", "manifest.json"),
		[]byte(`{"kind":"billet-secret-keys"}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", keyless.configPath, "--out",
		filepath.Join(collection, "keyless"), "--no-upload"}); err != nil {
		t.Errorf("a deployment with no key, backed up beside what it cannot judge: %v", err)
	}

	if err := os.RemoveAll(filepath.Join(collection, "secret-keys-0123")); err != nil {
		t.Fatalf("remove: %v", err)
	}

	// A DEPLOYMENT WITH KEYS, beside entries the look cannot read.
	keyed := newBackupFixture(t, true)
	sealedSecret(t, keyed, "v")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", keyed.configPath, "--out",
		filepath.Join(collection, "keyed"), "--no-upload", "--secret-keys-to",
		filepath.Join(t.TempDir(), "secret-key-backups")}); err != nil {
		t.Errorf("a deployment with keys, backed up beside entries the look cannot read: %v", err)
	}
}

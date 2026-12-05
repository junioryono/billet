package host

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/deployarchive"
	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/pgdump"
	"github.com/junioryono/billet/internal/sealing"
	"github.com/junioryono/billet/internal/state"
)

// sealedValue is a value sealed under an owner's data key, kept by the test as a
// caller of sealing keeps what it seals: the ledger holds the wrapped data key, never
// the value.
type sealedValue struct {
	Owner  string
	Sealed string
}

func sealedPlace(owner, dataKeyID string) sealing.ValuePlace {
	return sealing.ValuePlace{Domain: sealing.DomainWorkspaceSecrets, Owner: owner, DataKeyID: dataKeyID,
		Fields: []sealing.Field{{Name: "name", Value: "api/.env"}}}
}

func dataKeyPlaceOf(dk alloc.DataKey) sealing.DataKeyPlace {
	return sealing.DataKeyPlace{Domain: sealing.Domain(dk.Domain), Owner: dk.Owner, DataKeyID: dk.ID, KeyID: dk.KeyID}
}

// sealedSecret makes the fixture's first sealing key, as `billet sealing key init`
// does, and seals one value under it: the key file's id, and the sealed value.
func sealedSecret(t *testing.T, f backupFixture, value string) (string, sealedValue) {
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

	keyID, minted, _, err := app.MintSealingKey(t.Context(), a, f.stateDir, f.deployment, "operator test")
	if err != nil || !minted {
		t.Fatalf("MintSealingKey = %s, %v, %v", keyID, minted, err)
	}

	ring := app.SealingRing(t.Context(), cfg, f.deployment, a)
	owner := "repository:7777"

	dk, err := app.DataKeyFor(t.Context(), a, ring, sealing.DomainWorkspaceSecrets, owner)
	if err != nil {
		t.Fatalf("DataKeyFor: %v", err)
	}

	sealed, err := ring.SealValue(t.Context(), dataKeyPlaceOf(dk), dk.Wrapped, sealedPlace(owner, dk.ID),
		sealing.NewValue([]byte(value)))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}

	return keyID, sealedValue{Owner: owner, Sealed: sealed}
}

// openedOn opens a sealed value on the host whose config is cfgPath, through that
// host's own key files, reading the owner's data key from its ledger.
func openedOn(t *testing.T, cfgPath, deployment string, v sealedValue) (string, error) {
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

	opened, err := app.SealingRing(t.Context(), cfg, deployment, a).OpenValue(t.Context(), dataKeyPlaceOf(dk), dk.Wrapped,
		sealedPlace(v.Owner, dk.ID), v.Sealed)

	return string(opened.Reveal()), err
}

// THE LEDGER'S ARCHIVE CARRIES NO KEY, and the keys go to an archive of their own
// beside it (#1024).
func TestABackupWritesTheSealingKeysApartFromTheLedger(t *testing.T) {
	f := newBackupFixture(t, true)
	keyID, _ := sealedSecret(t, f, "JWT_SECRET_KEY=x\n")

	dest := filepath.Join(t.TempDir(), "backup")
	keysTo := filepath.Join(t.TempDir(), "sealing-key-backups")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
		"--no-upload", "--sealing-keys-to", keysTo}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	if _, err := deployarchive.Open(t.Context(), dest); err != nil {
		t.Fatalf("the ledger's archive does not open: %v", err)
	}

	// NOTHING IN THE LEDGER'S ARCHIVE IS A KEY FILE, or the keys' directory, by name or
	// by content: the key's hexadecimal is in no member, whatever its name.
	keyFile, err := os.ReadFile(filepath.Join(sealing.Dir(f.stateDir), sealing.FileName(keyID)))
	if err != nil {
		t.Fatalf("read the key file: %v", err)
	}

	keyHex := strings.Split(string(keyFile), "\n")[3]

	if err := filepath.WalkDir(dest, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.Name() == sealing.FileName(keyID) || d.Name() == sealing.DirName {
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

	a, err := sealing.ReadArchive(filepath.Join(keysTo, entries[0].Name()), f.deployment)
	if err != nil || len(a.Manifest.Keys) != 1 || a.Manifest.Keys[0].ID != keyID {
		t.Errorf("the key archive holds %+v, %v; want key %s", a.Manifest, err, keyID)
	}
}

// A SHREDDED DATA KEY IS IN NO ARCHIVE TAKEN AFTER THE SHRED. The live ledger file
// can still hold the deleted row's bytes in its free space (SQLite does not zero a
// deleted cell by default, measured 2026-12-01 with the pinned driver), so what a
// shred promises beyond billet never opening the key again is that the ledger's
// archive, a fresh copy of the live rows, does not carry it.
func TestAShreddedDataKeyIsInNoArchiveTakenAfterTheShred(t *testing.T) {
	f := newBackupFixture(t, true)
	_, v := sealedSecret(t, f, "JWT_SECRET_KEY=x\n")

	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}

	domain := string(sealing.DomainWorkspaceSecrets)

	dk, err := a.ExistingDataKey(t.Context(), domain, v.Owner)
	if err != nil {
		t.Fatalf("ExistingDataKey: %v", err)
	}

	closeDB()

	// carrying answers which members of a fresh backup carry the wrapped data key.
	carrying := func() []string {
		t.Helper()

		dest := filepath.Join(t.TempDir(), "backup")
		if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
			"--no-upload", "--sealing-keys-to", filepath.Join(t.TempDir(), "keys")}); err != nil {
			t.Fatalf("billet local backup: %v", err)
		}

		var found []string

		if err := filepath.WalkDir(dest, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}

			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}

			if bytes.Contains(body, []byte(dk.Wrapped)) {
				found = append(found, p)
			}

			return nil
		}); err != nil {
			t.Fatalf("walk: %v", err)
		}

		return found
	}

	// BEFORE THE SHRED a backup carries it, so the look below would find it.
	if found := carrying(); len(found) == 0 {
		t.Fatal("a backup before the shred carries no wrapped data key; the look cannot fail")
	}

	a, _, closeDB, err = app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}

	if err := a.ShredDataKey(t.Context(), domain, v.Owner, "operator test"); err != nil {
		t.Fatalf("ShredDataKey: %v", err)
	}

	closeDB()

	if found := carrying(); len(found) != 0 {
		t.Errorf("a backup after the shred carries the shredded data key in %v", found)
	}
}

// A LEDGER'S ARCHIVE NEVER LANDS IN THE IDENTITY DIRECTORY, which holds the keys,
// however the destination is spelt: through a link to it as well.
func TestABackupNeverWritesTheLedgerIntoTheIdentityDirectoryThroughALink(t *testing.T) {
	f := newBackupFixture(t, true)
	sealedSecret(t, f, "v")

	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(f.stateDir, alias); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out",
		filepath.Join(alias, "nightly"), "--no-upload", "--sealing-keys-to", filepath.Join(t.TempDir(), "keys")})
	if !errors.Is(err, app.ErrKeyArchivePlacement) {
		t.Errorf("a backup into the identity directory through a link: %v, want the refusal", err)
	}

	if _, err := os.Lstat(filepath.Join(f.stateDir, "nightly")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused backup wrote into the identity directory: %v", err)
	}
}

// A RESTORE THAT BRINGS ITS KEYS NEVER FETCHES THE LEDGER'S ARCHIVE INTO THEIRS, not
// even for a dry run, which keeps what it fetched.
func TestARestoreNeverFetchesTheLedgerIntoItsKeyArchive(t *testing.T) {
	stubLifecycleLock(t)

	withArchiveStore(t, newFakeArchiveStore())

	src := newBackupFixture(t, true)
	sealedSecret(t, src, "v")

	keys := filepath.Join(t.TempDir(), "keys")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out",
		filepath.Join(t.TempDir(), "backup"), "--sealing-keys-to", keys}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	entries, err := os.ReadDir(keys)
	if err != nil || len(entries) != 1 {
		t.Fatalf("the key archives: %d, %v", len(entries), err)
	}

	keyArchive := filepath.Join(keys, entries[0].Name())

	tgt := newBackupFixture(t, false)

	// The identity directory, there, through a link to it; and the collection the
	// key archive sits in, below a directory already there.
	if err := os.MkdirAll(tgt.stateDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(tgt.stateDir, alias); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if err := os.Mkdir(filepath.Join(keys, "incoming"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// The key archive named through a link: where it really sits is held apart too.
	links := filepath.Join(t.TempDir(), "links")
	if err := os.Mkdir(links, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	linked := filepath.Join(links, "current")
	if err := os.Symlink(keyArchive, linked); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if err := os.Mkdir(filepath.Join(keys, "incoming-linked"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	err = cmdLocalRestore(t.Context(), processEnv(), []string{"--config", tgt.configPath, "--from-backup", "latest",
		"--into", filepath.Join(keys, "incoming-linked", "night"), "--sealing-keys", linked, "--old-controller-fenced",
		"--dry-run"})
	if !errors.Is(err, app.ErrKeyArchivePlacement) || !strings.Contains(err.Error(), "one inside the other") {
		t.Errorf("a fetch into the collection of a key archive named through a link: %v, want the refusal", err)
	}

	if _, err := os.Lstat(filepath.Join(keys, "incoming-linked", "night")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused fetch wrote into the key archive's collection: %v", err)
	}

	// WITHOUT --sealing-keys TOO: a fetch is never placed inside a key archive.
	bare := filepath.Join(keyArchive, "bare")

	err = cmdLocalRestore(t.Context(), processEnv(), []string{"--config", tgt.configPath, "--from-backup", "latest",
		"--into", bare, "--old-controller-fenced", "--dry-run"})
	if !errors.Is(err, app.ErrKeyArchivePlacement) {
		t.Errorf("a fetch with no keys into a key archive: %v, want the refusal", err)
	}

	if _, err := os.Lstat(bare); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused fetch wrote %s: %v", bare, err)
	}

	for name, into := range map[string]string{
		"the key archive":              filepath.Join(keyArchive, "download"),
		"the key archive's collection": filepath.Join(keys, "incoming", "night"),
		"the identity directory":       filepath.Join(alias, "night"),
	} {
		err = cmdLocalRestore(t.Context(), processEnv(), []string{"--config", tgt.configPath, "--from-backup",
			"latest", "--into", into, "--sealing-keys", keyArchive, "--old-controller-fenced", "--dry-run"})
		if !errors.Is(err, app.ErrKeyArchivePlacement) {
			t.Errorf("a fetch into %s: %v, want the refusal", name, err)
		}

		if _, err := os.Lstat(into); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the refused fetch into %s wrote %s: %v", name, into, err)
		}
	}
}

// A KEY ARCHIVE NAMED BY A RELATIVE PATH IS PLACED WHERE IT IS READ FROM: from a
// working directory reached through a link, whose $PWD spells it there, "../archive"
// is the archive beside the real directory, and the fetch is held apart from that
// one's collection.
func TestARelativeKeyArchiveIsPlacedWhereItIsRead(t *testing.T) {
	stubLifecycleLock(t)

	withArchiveStore(t, newFakeArchiveStore())

	src := newBackupFixture(t, true)
	sealedSecret(t, src, "v")

	base := t.TempDir()
	keys := filepath.Join(base, "vault", "keys")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out",
		filepath.Join(t.TempDir(), "backup"), "--sealing-keys-to", keys}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	entries, err := os.ReadDir(keys)
	if err != nil || len(entries) != 1 {
		t.Fatalf("the key archives: %d, %v", len(entries), err)
	}

	for _, d := range []string{filepath.Join(keys, "work"), filepath.Join(keys, "incoming"),
		filepath.Join(base, "aliases")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}

	work := filepath.Join(base, "aliases", "work")
	if err := os.Symlink(filepath.Join(keys, "work"), work); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	t.Chdir(work)

	tgt := newBackupFixture(t, false)
	into := filepath.Join(keys, "incoming", "night")

	err = cmdLocalRestore(t.Context(), processEnv(), []string{"--config", tgt.configPath, "--from-backup", "latest",
		"--into", into, "--sealing-keys", filepath.Join("..", entries[0].Name()), "--old-controller-fenced",
		"--dry-run"})
	if !errors.Is(err, app.ErrKeyArchivePlacement) {
		t.Errorf("a fetch into the collection of a key archive named relatively: %v, want the refusal", err)
	}

	if _, err := os.Lstat(into); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused fetch wrote %s: %v", into, err)
	}
}

// A KEY ARCHIVE'S PATH IS RESOLVED AS IT IS SPELT: a ".." after a link leaves the
// link's target, not its name, and a path that does not resolve is refused, never
// taken for one that does.
func TestAKeyArchivePathIsResolvedAsItIsSpelt(t *testing.T) {
	base := t.TempDir()

	for _, d := range []string{"vault/work", "vault/archive", "archive", "missing-parent"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}

	if err := os.Symlink(filepath.Join(base, "vault", "work"), filepath.Join(base, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	physical, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	t.Chdir(base)

	if got, err := app.PhysicalPath("link/../archive"); err != nil ||
		got != filepath.Join(physical, "vault", "archive") {
		t.Errorf("link/../archive = %q, %v; want the archive beside the link's target", got, err)
	}

	if got, err := app.PhysicalPath(base + "/link/../archive"); err != nil ||
		got != filepath.Join(physical, "vault", "archive") {
		t.Errorf("an absolute link/../archive = %q, %v; want the archive beside the link's target", got, err)
	}

	if got, err := app.PhysicalPath(base + "/absent/../archive"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a path through a directory that is not there = %q, %v; want it refused", got, err)
	}

	// A spelling the kernel refuses is refused: leaving a link's target by ".."
	// needs search permission on it. Root has it everywhere.
	if os.Geteuid() == 0 {
		return
	}

	locked := filepath.Join(base, "vault", "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.Symlink(locked, filepath.Join(base, "into-locked")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(locked, 0o700); err != nil {
			t.Errorf("restore the directory's mode: %v", err)
		}
	})

	// A process the kernel lets search anything (CAP_DAC_READ_SEARCH) is not refused.
	if _, err := os.Stat("into-locked/../archive"); err == nil {
		return
	}

	if got, err := app.PhysicalPath("into-locked/../archive"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a path the kernel refuses = %q, %v; want it refused", got, err)
	}
}

// A COLLECTION NOT MADE YET HOLDS NOTHING: the first backup of a restored host, whose
// fetched archive sits beside the identity directory before the key collection is
// made there, is not refused for what the collection's parent holds.
func TestAKeyCollectionNotMadeYetHoldsNothing(t *testing.T) {
	f := newBackupFixture(t, true)
	sealedSecret(t, f, "v")

	root := t.TempDir()

	fetched := filepath.Join(root, "billet-backup-fetched")
	if err := os.Mkdir(fetched, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.WriteFile(filepath.Join(fetched, "manifest.json"), []byte(`{"kind":"billet-deployment-backup"}`),
		0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out",
		filepath.Join(root, "backups", "night"), "--no-upload", "--sealing-keys-to",
		filepath.Join(root, "sealing-key-backups")}); err != nil {
		t.Errorf("the first backup beside a fetched archive, its key collection not made yet: %v", err)
	}
}

// THE KEYS' PLACEMENT IS JUDGED AGAIN FOR THE KEYS THE ARCHIVED LEDGER NAMES, before
// they are written: a PostgreSQL ledger whose first key was made between the check
// before the dump and the dump was never judged by the first check, which saw none.
// Here the ledger names a key, and the keys' destination sits beside the ledger's
// archive, as that first check would have refused.
func TestTheKeysArePlacedAgainBeforeTheyAreWritten(t *testing.T) {
	f := newBackupFixture(t, true)
	sealedSecret(t, f, "v")

	// A REAL ARCHIVE of the ledger, its keys put elsewhere.
	collection := t.TempDir()
	dest := filepath.Join(collection, "2026-12-01")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
		"--no-upload", "--sealing-keys-to", filepath.Join(t.TempDir(), "elsewhere")}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	db, err := openStateAdmin(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	defer func() { _ = db.Close() }()

	keysTo := filepath.Join(collection, "keys")

	err = backupSealingKeys(t.Context(), processEnv(), cfg, db, f.deployment, dest, keysTo, nil)
	if !errors.Is(err, app.ErrKeyArchivePlacement) {
		t.Errorf("keys beside the ledger's archive, never judged before: %v, want the refusal", err)
	}

	if _, err := os.Lstat(keysTo); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused keys were written to %s: %v", keysTo, err)
	}

	// UNDER THE STORE IDENTITY BACKEND the key files left here are not keys this
	// deployment holds: the backup refuses to archive them, and check says why none
	// opens, never that this host holds them all.
	stored := *cfg
	server := *cfg.Server
	server.Identity = &config.IdentityConfig{Backend: config.IdentitySSM}
	stored.Server = &server

	if err := backupSealingKeys(t.Context(), processEnv(), &stored, db, f.deployment, dest,
		filepath.Join(t.TempDir(), "keys"), nil); !errors.Is(err, app.ErrSealingKeysNotHere) {
		t.Errorf("a backup's keys under the store identity backend: %v, want ErrSealingKeysNotHere", err)
	}

	a, err := app.NewAllocator(&stored, db)
	if err != nil {
		t.Fatalf("NewAllocator: %v", err)
	}

	var said bytes.Buffer

	reportSealingKeys(t.Context(), cli.Env{Stdout: &said, Stderr: &said}, &stored, a, false)

	if !strings.Contains(said.String(), "is a key file, which the store identity backend refuses: nothing sealed "+
		"under it opens here") || strings.Contains(said.String(), "holds every one") {
		t.Errorf("check under the store identity backend said:\n%s", said.String())
	}

	// A SQLITE ARCHIVE WITH NO COPY OF ITS LEDGER is refused, never read from the live
	// ledger, which may name a key the archive's ledger never did.
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	elsewhere := filepath.Join(t.TempDir(), "keys")

	if err := backupSealingKeys(t.Context(), processEnv(), cfg, db, f.deployment, empty,
		elsewhere, nil); err == nil || !strings.Contains(err.Error(), "holds no copy of the SQLite ledger") {
		t.Errorf("a SQLite archive with no copy of its ledger: %v, want it refused", err)
	}

	if _, err := os.Lstat(elsewhere); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("keys were written for an archive with no ledger: %v", err)
	}
}

// A LEDGER THAT NAMES A KEY, BACKED UP WITH NOWHERE FOR THE KEY, FAILS: after its
// archive is written, so the ledger is still safe, and naming the flag.
func TestABackupOfALedgerNamingKeysFailsWithoutSomewhereForThem(t *testing.T) {
	f := newBackupFixture(t, true)
	sealedSecret(t, f, "v")

	dest := filepath.Join(t.TempDir(), "backup")

	err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest, "--no-upload"})
	if err == nil || !strings.Contains(err.Error(), "--sealing-keys-to") {
		t.Fatalf("a backup with no place for the keys: %v, want a failure naming --sealing-keys-to", err)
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
			"--no-upload", "--sealing-keys-to", refused})
		if !errors.Is(err, app.ErrKeyArchivePlacement) {
			t.Errorf("--sealing-keys-to %s: %v, want the refusal", refused, err)
		}

		if _, err := os.Lstat(dest); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a refused backup wrote %s: %v", dest, err)
		}
	}

	// A DIRECTORY WHOSE NAME BEGINS WITH TWO DOTS IS NOT A PARENT: one beside the
	// ledger's collection, not in it, is accepted.
	beside, err := sealingKeysDestination(filepath.Join(filepath.Dir(dest), "..", "..keys"), dest, f.stateDir)
	if err != nil || beside == "" {
		t.Errorf("a directory beside the ledger's collection was refused: %q, %v", beside, err)
	}
}

// THE PACKAGED BACKUP UNIT ARCHIVES THE KEYS WHERE ITS SANDBOX LETS IT WRITE: its
// ExecStart names --sealing-keys-to as the directory the unit's paths declare, and its
// StateDirectory creates that directory.
func TestThePackagedBackupUnitArchivesTheKeysApart(t *testing.T) {
	unit, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "billet-backup.service"))
	if err != nil {
		t.Fatalf("read the unit: %v", err)
	}

	if want := "StateDirectory=billet/backups billet/" + filepath.Base(localSealingKeyBackupDir) + "\n"; !strings.Contains(
		string(unit), want) {
		t.Errorf("the packaged backup unit does not say %q", want)
	}

	// THE UNIT'S OWN COMMAND LINE IS RUN, its packaged paths moved under a test
	// directory and nothing else changed: a flag renamed on one side and not the other
	// fails here, not on a host's first night.
	const command = "/usr/bin/billet local backup "

	var args []string

	for _, line := range strings.Split(string(unit), "\n") {
		if i := strings.Index(line, command); strings.HasPrefix(line, "ExecStart=") && i >= 0 {
			args = strings.Fields(strings.TrimSuffix(strings.TrimSpace(line[i+len(command):]), "'"))
		}
	}

	// A shell substitution is one argument, however many words are inside it.
	for i := 0; i < len(args); i++ {
		for strings.Count(args[i], "$(") > strings.Count(args[i], ")") && i+1 < len(args) {
			args[i] += " " + args[i+1]
			args = append(args[:i+1], args[i+2:]...)
		}
	}

	if len(args) == 0 {
		t.Fatalf("the packaged backup unit runs no %q", command)
	}

	f := newBackupFixture(t, true)
	sealedSecret(t, f, "v")

	moved := t.TempDir()
	backups, keys := filepath.Join(moved, "backups"), filepath.Join(moved, "sealing-key-backups")

	oldBackups, oldKeys := localBackupDir, localSealingKeyBackupDir
	t.Cleanup(func() { localBackupDir, localSealingKeyBackupDir = oldBackups, oldKeys })

	// The packaged root moves under the test's directory, keeping every byte after
	// it, and the date the shell would print becomes a fixed one.
	date := regexp.MustCompile(`\$\([^)]*\)`)

	for i, a := range args {
		switch {
		case a == "/etc/billet/billet.yaml":
			args[i] = f.configPath
		case strings.HasPrefix(a, oldBackups+"/"):
			args[i] = backups + date.ReplaceAllString(strings.TrimPrefix(a, oldBackups), "2026-12-01T00-00-00Z")
		case a == oldKeys:
			args[i] = keys
		case strings.HasPrefix(a, "/"):
			t.Fatalf("the packaged backup unit names %s, which this test does not move", a)
		}
	}

	localBackupDir, localSealingKeyBackupDir = backups, keys

	if err := cmdLocalBackup(t.Context(), processEnv(), args); err != nil {
		t.Fatalf("the packaged backup unit's command %v: %v", args, err)
	}

	if entries, err := os.ReadDir(keys); err != nil || len(entries) != 1 {
		t.Errorf("the packaged backup unit's command wrote %d key archives under %s (%v); want one", len(entries),
			keys, err)
	}
}

// A KEY ARCHIVE OLDER THAN A ROTATION COMPLETES THE RESTORE AND SAYS WHICH KEY IS
// STILL MISSING: the restore is never reported failed for it, and never silently whole.
func TestARestoreWithAnOlderKeyArchiveNamesTheKeyItLacks(t *testing.T) {
	stubLifecycleLock(t)

	src := newBackupFixture(t, true)
	sealedSecret(t, src, "v")

	keysTo := filepath.Join(t.TempDir(), "sealing-key-backups")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out",
		filepath.Join(t.TempDir(), "first"), "--no-upload", "--sealing-keys-to", keysTo}); err != nil {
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

	newKey, _, _, err := app.RotateSealingKey(t.Context(), a, app.SealingRing(t.Context(), cfg, src.deployment, a),
		src.stateDir, "operator test")

	closeDB()

	if err != nil {
		t.Fatalf("RotateSealingKey: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "second")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out", dest,
		"--no-upload", "--sealing-keys-to", filepath.Join(t.TempDir(), "elsewhere")}); err != nil {
		t.Fatalf("the second backup: %v", err)
	}

	tgt := newBackupFixture(t, false)
	clearAppKey(t, tgt)

	var restoreErr error

	out := capture(t, func() {
		restoreErr = cmdLocalRestore(t.Context(), processEnv(),
			[]string{"--config", tgt.configPath, "--from", dest, "--old-controller-fenced", "--sealing-keys", olderKeys})
	})

	if restoreErr != nil {
		t.Fatalf("a restore given an older key archive failed: %v\n%s", restoreErr, out)
	}

	if !strings.Contains(out, "names key "+newKey) || !strings.Contains(out, "WARN") {
		t.Errorf("the restore did not name the rotated key it lacks:\n%s", out)
	}
}

// A BACKUP RESTORED WITHOUT THE KEY-ENCRYPTION KEY OPENS NO VALUE, and restored with
// its key archive opens every one (#1024's done-when).
func TestARestoredLedgerOpensItsValuesOnlyWithItsKeyArchive(t *testing.T) {
	stubLifecycleLock(t)

	src := newBackupFixture(t, true)
	_, secretID := sealedSecret(t, src, "JWT_SECRET_KEY=restored\n")

	dest := filepath.Join(t.TempDir(), "backup")
	keysTo := filepath.Join(t.TempDir(), "sealing-key-backups")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out", dest,
		"--no-upload", "--sealing-keys-to", keysTo}); err != nil {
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

	if got, err := openedOn(t, without.configPath, src.deployment, secretID); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Errorf("a ledger restored without its keys opened %q (%v)", got, err)
	}

	with := newBackupFixture(t, false)
	clearAppKey(t, with)

	if err := cmdLocalRestore(t.Context(), processEnv(), []string{"--config", with.configPath, "--from", dest,
		"--old-controller-fenced", "--sealing-keys", keyArchive}); err != nil {
		t.Fatalf("restore with the keys: %v", err)
	}

	if got, err := openedOn(t, with.configPath, src.deployment, secretID); err != nil ||
		got != "JWT_SECRET_KEY=restored\n" {
		t.Errorf("a ledger restored with its keys opened %q, %v", got, err)
	}
}

// A SHRED REACHES A BACKUP TAKEN BEFORE IT ONCE THE KEY-ENCRYPTION KEY THAT WRAPPED
// THE SHREDDED DATA KEY IS DESTROYED, ADR-039's procedure: rotate, retire the old key,
// delete its file and every key archive holding it. Until then the earlier backup
// opens the shredded value; after, it opens nothing at all, a value never shredded
// included, which is the procedure's cost.
func TestAShredReachesAnEarlierBackupOnceItsKeyIsDestroyed(t *testing.T) {
	stubLifecycleLock(t)

	src := newBackupFixture(t, true)
	oldKey, shredded := sealedSecret(t, src, "shredded")

	cfg, err := config.Load(src.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	domain := string(sealing.DomainWorkspaceSecrets)

	operator := func(do func(a *alloc.Allocator)) {
		t.Helper()

		a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
		if err != nil {
			t.Fatalf("OpenOperatorWith: %v", err)
		}
		defer closeDB()

		do(a)
	}

	// A SECOND OWNER'S VALUE, which is never shredded.
	var kept sealedValue

	operator(func(a *alloc.Allocator) {
		ring := app.SealingRing(t.Context(), cfg, src.deployment, a)

		dk, err := app.DataKeyFor(t.Context(), a, ring, sealing.Domain(domain), "repository:8888")
		if err != nil {
			t.Fatalf("DataKeyFor: %v", err)
		}

		sealed, err := ring.SealValue(t.Context(), dataKeyPlaceOf(dk), dk.Wrapped, sealedPlace("repository:8888", dk.ID),
			sealing.NewValue([]byte("kept")))
		if err != nil {
			t.Fatalf("seal: %v", err)
		}

		kept = sealedValue{Owner: "repository:8888", Sealed: sealed}
	})

	backup := func(keysTo string) (string, string) {
		t.Helper()

		dest := filepath.Join(t.TempDir(), "backup")
		if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out", dest,
			"--no-upload", "--sealing-keys-to", keysTo}); err != nil {
			t.Fatalf("billet local backup: %v", err)
		}

		entries, err := os.ReadDir(keysTo)
		if err != nil || len(entries) != 1 {
			t.Fatalf("the key archives under %s: %d, %v", keysTo, len(entries), err)
		}

		return dest, filepath.Join(keysTo, entries[0].Name())
	}

	restoredOpens := func(ledger, keys string) (map[string]string, map[string]error) {
		t.Helper()

		tgt := newBackupFixture(t, false)
		clearAppKey(t, tgt)

		if err := cmdLocalRestore(t.Context(), processEnv(), []string{"--config", tgt.configPath, "--from", ledger,
			"--old-controller-fenced", "--sealing-keys", keys}); err != nil {
			t.Fatalf("restore: %v", err)
		}

		got, errs := map[string]string{}, map[string]error{}
		for name, v := range map[string]sealedValue{"the shredded value": shredded, "the kept value": kept} {
			got[name], errs[name] = openedOn(t, tgt.configPath, src.deployment, v)
		}

		return got, errs
	}

	earlier, earlierKeys := backup(filepath.Join(t.TempDir(), "keys-before"))

	// THE SHRED, then the procedure's rotation and retirement.
	operator(func(a *alloc.Allocator) {
		if err := a.ShredDataKey(t.Context(), domain, shredded.Owner, "operator test"); err != nil {
			t.Fatalf("ShredDataKey: %v", err)
		}

		if _, _, _, err := app.RotateSealingKey(t.Context(), a, app.SealingRing(t.Context(), cfg, src.deployment, a),
			src.stateDir, "operator test"); err != nil {
			t.Fatalf("RotateSealingKey: %v", err)
		}

		if _, err := app.RetireSealingKey(t.Context(), a, src.stateDir, src.deployment, oldKey,
			"operator test"); err != nil {
			t.Fatalf("RetireSealingKey: %v", err)
		}
	})

	// UNTIL THE OLD KEY IS DESTROYED, the earlier backup opens the shredded value: a
	// key archive taken now still holds the retired key.
	_, retiredKeys := backup(filepath.Join(t.TempDir(), "keys-retired"))

	if got, errs := restoredOpens(earlier, retiredKeys); errs["the shredded value"] != nil ||
		got["the shredded value"] != "shredded" {
		t.Fatalf("before the old key was destroyed the earlier backup opened %q, %v; the control is wrong",
			got["the shredded value"], errs["the shredded value"])
	}

	// THE OLD KEY DESTROYED: its retired file, and every key archive that holds it.
	for _, gone := range []string{filepath.Join(sealing.Dir(src.stateDir), sealing.RetiredName,
		sealing.FileName(oldKey)), earlierKeys, retiredKeys} {
		if err := os.RemoveAll(gone); err != nil {
			t.Fatalf("destroy %s: %v", gone, err)
		}
	}

	_, afterKeys := backup(filepath.Join(t.TempDir(), "keys-after"))

	got, errs := restoredOpens(earlier, afterKeys)
	for name := range got {
		if !errors.Is(errs[name], sealing.ErrKeyAbsent) {
			t.Errorf("after the old key was destroyed the earlier backup opened %s as %q, %v; want ErrKeyAbsent",
				name, got[name], errs[name])
		}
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
		"--no-upload", "--sealing-keys-to", filepath.Join(t.TempDir(), "k")}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	otherKeys := filepath.Join(t.TempDir(), "other-keys")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", other.configPath, "--out",
		filepath.Join(t.TempDir(), "b"), "--no-upload", "--sealing-keys-to", otherKeys}); err != nil {
		t.Fatalf("billet local backup of the other deployment: %v", err)
	}

	entries, err := os.ReadDir(otherKeys)
	if err != nil || len(entries) != 1 {
		t.Fatalf("the other key archives: %d, %v", len(entries), err)
	}

	tgt := newBackupFixture(t, false)
	clearAppKey(t, tgt)

	err = cmdLocalRestore(t.Context(), processEnv(), []string{"--config", tgt.configPath, "--from", dest,
		"--old-controller-fenced", "--sealing-keys", filepath.Join(otherKeys, entries[0].Name())})
	if !errors.Is(err, sealing.ErrNotThisDeployment) {
		t.Fatalf("a restore given another deployment's keys: %v, want ErrNotThisDeployment", err)
	}

	if _, found, err := state.PeekDeploymentID(tgt.stateDir); err != nil || found {
		t.Errorf("the refused restore installed the deployment anyway (found %v, %v)", found, err)
	}
}

// BILLET CHECK SAYS WHETHER THIS HOST HOLDS EVERY KEY ITS LEDGER NAMES, and names one
// it lacks: the state a promoted standby or a restore without its keys is in.
func TestCheckNamesASealingKeyThisHostLacks(t *testing.T) {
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

	// THE KEY IT HOLDS, BY ITS FINGERPRINT, what an operator compares between two
	// controllers before retiring one (#1531): the file's own, computed from the key.
	k, err := sealing.Read(sealing.Dir(f.stateDir), f.deployment, keyID)
	if err != nil {
		t.Fatalf("read the key: %v", err)
	}

	held := "holds key " + keyID + " (current), fingerprint " + sealing.Fingerprint(f.deployment, keyID, k)

	if out := check(); !strings.Contains(out, "holds every one of the ledger's 1 sealing keys") ||
		!strings.Contains(out, held) {
		t.Errorf("check does not say the one key is held, by its fingerprint:\n%s", out)
	}

	keyPath := filepath.Join(sealing.Dir(f.stateDir), sealing.FileName(keyID))
	if err := os.Rename(keyPath, filepath.Join(t.TempDir(), "moved")); err != nil {
		t.Fatalf("move the key away: %v", err)
	}

	out := check()
	if !strings.Contains(out, "WARN key "+keyID) || !strings.Contains(out, "is absent here") {
		t.Errorf("check does not name the key this host lacks:\n%s", out)
	}

	if strings.Contains(out, "holds key "+keyID) {
		t.Errorf("check lists a key this host no longer holds:\n%s", out)
	}
}

// A RECOVERY PUTS THE LEDGER BACK OVER ITSELF AND LEAVES THE KEYS WHERE THEY ARE: they
// are not the archive's to replace, and the recovered ledger's values open under them.
func TestRecoverLeavesTheSealingKeysAlone(t *testing.T) {
	stubLifecycleLock(t)

	f := newBackupFixture(t, true)
	keyID, secretID := sealedSecret(t, f, "kept-through-recovery")

	keyPath := filepath.Join(sealing.Dir(f.stateDir), sealing.FileName(keyID))

	before, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read the key file: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "backup")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
		"--no-upload", "--sealing-keys-to", filepath.Join(t.TempDir(), "k")}); err != nil {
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

	keyPath := filepath.Join(sealing.Dir(f.stateDir), sealing.FileName(keyID))

	original, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	other, err := sealing.NewKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	body, err := sealing.Encode(f.deployment, keyID, other)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	if err := os.WriteFile(keyPath, body, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	// AN IMPORT NEVER REPLACES A FILE, so the way back moves the wrong one aside first.
	if out := check(); !strings.Contains(out, "WARN key "+keyID) ||
		!strings.Contains(out, "not the key the ledger recorded") ||
		!strings.Contains(out, "move "+keyPath+" aside, since an import never replaces a file") {
		t.Errorf("check does not name a key file holding another key, and how to put it back:\n%s", out)
	}

	// ANOTHER DEPLOYMENT'S FILE UNDER ITS NAME, and found among the retired: the file named
	// is the one there.
	body, err = sealing.Encode(strings.Repeat("9", 32), keyID, other)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	if err := os.Remove(keyPath); err != nil {
		t.Fatalf("remove: %v", err)
	}

	retiredPath := filepath.Join(sealing.Dir(f.stateDir), sealing.RetiredName, sealing.FileName(keyID))

	if err := os.MkdirAll(filepath.Dir(retiredPath), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.WriteFile(retiredPath, body, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if out := check(); !strings.Contains(out, "is another deployment's (its file holds another's key)") ||
		!strings.Contains(out, "move "+retiredPath+" aside") || strings.Contains(out, "move "+keyPath) {
		t.Errorf("check does not name another deployment's file where it is:\n%s", out)
	}

	// A WRONG FILE IN BOTH PLACES: both are named, since an import judges both.
	if err := os.WriteFile(keyPath, body, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if out := check(); !strings.Contains(out, "move "+keyPath+" and "+retiredPath+" aside") {
		t.Errorf("check does not name both wrong files:\n%s", out)
	}

	if err := os.Remove(retiredPath); err != nil {
		t.Fatalf("remove: %v", err)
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

	_, _, _, rerr := app.RotateSealingKey(t.Context(), a, app.SealingRing(t.Context(), cfg, f.deployment, a),
		f.stateDir, "operator test")

	closeDB()

	if rerr != nil {
		t.Fatalf("rotate: %v", rerr)
	}

	// ROTATED AWAY FROM, IT WRAPS NOTHING NOW and is still what a ledger restored from before
	// the rotation needs: said so held, and said so lost, with the import that puts it back.
	if out := check(); !strings.Contains(out, "holds key "+keyID+" (previous)") ||
		!strings.Contains(out, "it wraps nothing now, and a ledger restored from before its rotation needs it") {
		t.Errorf("check does not say a held previous key wraps nothing now:\n%s", out)
	}

	if err := os.Remove(keyPath); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if out := check(); !strings.Contains(out, "WARN key "+keyID+" (previous) is absent here: it wraps nothing now") ||
		!strings.Contains(out, "`billet sealing key import --from <archive>` puts it back") ||
		strings.Contains(out, "aside, since an import never replaces a file") {
		t.Errorf("check does not say a lost previous key wraps nothing now and how to put it back:\n%s", out)
	}

	if err := os.WriteFile(keyPath, original, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	a, _, closeDB, err = app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}

	_, terr := app.RetireSealingKey(t.Context(), a, f.stateDir, f.deployment, keyID, "operator test")

	closeDB()

	if terr != nil {
		t.Fatalf("retire: %v", terr)
	}

	if err := os.Remove(filepath.Join(sealing.Dir(f.stateDir), sealing.RetiredName,
		sealing.FileName(keyID))); err != nil {
		t.Fatalf("remove: %v", err)
	}

	stageKeys(t, cfg, `INSERT INTO sealing_keys (id, provider, ref, fingerprint, state, created_by, created_at)
		VALUES ('dddddddddddddddddddddddddddddddd', 'hsm', 'slot-1', '', 'previous', 'test', '2026-12-01T00:00:00Z')`)

	unknown := ""

	for line := range strings.Lines(check()) {
		if strings.Contains(line, "key dddddddddddddddddddddddddddddddd") {
			unknown += line
		}
	}

	if !strings.Contains(unknown, "held by a provider this billet does not know") ||
		!strings.Contains(unknown, "a billet that knows its provider opens it, and no import does") ||
		strings.Contains(unknown, "import --from") {
		t.Errorf("check of a key of an unknown provider said:\n%s", unknown)
	}

	stageKeys(t, cfg, `DELETE FROM sealing_keys WHERE id = 'dddddddddddddddddddddddddddddddd'`)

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
	keysTo := filepath.Join(t.TempDir(), "sealing-key-backups")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out", dest,
		"--no-upload", "--sealing-keys-to", keysTo}); err != nil {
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
	other, err := sealing.NewKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	if err := sealing.Install(durablefile.Installer{}, sealing.Dir(tgt.stateDir), src.deployment, keyID,
		other); err != nil {
		t.Fatalf("install: %v", err)
	}

	var restoreErr error

	out := capture(t, func() {
		restoreErr = cmdLocalRestore(t.Context(), processEnv(), []string{"--config", tgt.configPath, "--from", dest,
			"--old-controller-fenced", "--sealing-keys", filepath.Join(keysTo, entries[0].Name())})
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

	keysTo := filepath.Join(t.TempDir(), "sealing-key-backups")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out",
		filepath.Join(t.TempDir(), "first"), "--no-upload", "--sealing-keys-to", keysTo}); err != nil {
		t.Fatalf("the first backup: %v", err)
	}

	// THE LEDGER'S ARCHIVE AMONG THE KEY ARCHIVES.
	among := filepath.Join(keysTo, "ledger")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", among,
		"--no-upload", "--sealing-keys-to", filepath.Join(t.TempDir(), "k")}); !errors.Is(err,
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
		"--no-upload", "--sealing-keys-to", filepath.Join(link, "keys")}); !errors.Is(err,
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
		"--no-upload", "--sealing-keys-to", keysBeside})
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
		filepath.Join(t.TempDir(), "elsewhere"), "--no-upload", "--sealing-keys-to", collection}); err != nil {
		t.Fatalf("a backup with its keys where an export might put them: %v", err)
	}

	late := filepath.Join(collection, "2026-11-30")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", late,
		"--no-upload", "--sealing-keys-to", filepath.Join(t.TempDir(), "k")}); !errors.Is(err,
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
	keys := filepath.Join(root, "sealing-key-backups")

	oldBackups, oldKeys := localBackupDir, localSealingKeyBackupDir
	localBackupDir, localSealingKeyBackupDir = backups, keys

	t.Cleanup(func() { localBackupDir, localSealingKeyBackupDir = oldBackups, oldKeys })

	for _, night := range []string{"2026-11-29", "2026-11-30"} {
		if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out",
			filepath.Join(backups, night), "--no-upload", "--sealing-keys-to", keys}); err != nil {
			t.Fatalf("the packaged backup of %s: %v", night, err)
		}
	}

	if err := os.Rename(filepath.Join(backups, "2026-11-29"), filepath.Join(root, "billet-backup-fetched")); err != nil {
		t.Fatalf("stand in for a fetched archive: %v", err)
	}

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out",
		filepath.Join(backups, "2026-12-01"), "--no-upload", "--sealing-keys-to", keys}); err != nil {
		t.Errorf("the packaged backup beside a fetched archive: %v", err)
	}

	// A LEDGER'S ARCHIVE INSIDE THE PACKAGED KEY COLLECTION is refused though no key
	// archive is there to find: the collection is the key archives' by name.
	empty := filepath.Join(t.TempDir(), "sealing-key-backups")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	localSealingKeyBackupDir = empty

	into := filepath.Join(empty, "ledger")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", into,
		"--no-upload", "--sealing-keys-to", keys}); !errors.Is(err, app.ErrKeyArchivePlacement) {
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
		"--no-upload", "--sealing-keys-to", filepath.Join(t.TempDir(), "k")}); err != nil {
		t.Fatalf("billet local backup: %v", err)
	}

	forger := sealing.Dir(t.TempDir())

	other, err := sealing.NewKey()
	if err != nil {
		t.Fatalf("key: %v", err)
	}

	if err := sealing.Install(durablefile.Installer{}, forger, src.deployment, keyID, other); err != nil {
		t.Fatalf("install: %v", err)
	}

	forged, _, _, err := sealing.WriteArchive(durablefile.Installer{}, forger, src.deployment,
		[]sealing.Want{{ID: keyID, Fingerprint: sealing.Fingerprint(src.deployment, keyID, other),
			Required: true}}, filepath.Join(t.TempDir(), "forged"), time.Now())
	if err != nil {
		t.Fatalf("forge: %v", err)
	}

	tgt := newBackupFixture(t, false)
	clearAppKey(t, tgt)

	var restoreErr error

	out := capture(t, func() {
		restoreErr = cmdLocalRestore(t.Context(), processEnv(), []string{"--config", tgt.configPath, "--from", dest,
			"--old-controller-fenced", "--sealing-keys", forged})
	})

	if restoreErr != nil {
		t.Fatalf("a restore given a forged key archive failed: %v\n%s", restoreErr, out)
	}

	if !strings.Contains(out, "is not the key this ledger names") || !strings.Contains(out, "names key "+keyID) {
		t.Errorf("the restore did not refuse the forged key and name the one it lacks:\n%s", out)
	}

	if current, retired, err := sealing.Present(sealing.Dir(tgt.stateDir)); err != nil ||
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
	keysTo := filepath.Join(t.TempDir(), "sealing-key-backups")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", src.configPath, "--out", dest,
		"--no-upload", "--sealing-keys-to", keysTo}); err != nil {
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
		"--old-controller-fenced", "--sealing-keys", filepath.Join(keysTo, entries[0].Name())}); err != nil {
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
		[]byte(`{"kind":"billet-sealing-keys"}`), 0o000); err != nil {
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

	if err := os.MkdirAll(filepath.Join(collection, "sealing-keys-0123"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if err := os.WriteFile(filepath.Join(collection, "sealing-keys-0123", "manifest.json"),
		[]byte(`{"kind":"billet-sealing-keys"}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", keyless.configPath, "--out",
		filepath.Join(collection, "keyless"), "--no-upload"}); err != nil {
		t.Errorf("a deployment with no key, backed up beside what it cannot judge: %v", err)
	}

	if err := os.RemoveAll(filepath.Join(collection, "sealing-keys-0123")); err != nil {
		t.Fatalf("remove: %v", err)
	}

	// A DEPLOYMENT WITH KEYS, beside entries the look cannot read: a process that reads
	// them anyway (root, or one the kernel lets read anything) would rightly refuse the
	// key archive it then identifies, so the case is the one this process cannot read.
	if _, err := os.ReadFile(filepath.Join(collection, "unreadable", "manifest.json")); err == nil {
		return
	}

	keyed := newBackupFixture(t, true)
	sealedSecret(t, keyed, "v")

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", keyed.configPath, "--out",
		filepath.Join(collection, "keyed"), "--no-upload", "--sealing-keys-to",
		filepath.Join(t.TempDir(), "sealing-key-backups")}); err != nil {
		t.Errorf("a deployment with keys, backed up beside entries the look cannot read: %v", err)
	}
}

// A LEDGER WHOSE KEYS ARE ALL IN KMS BACKS UP WITH NO KEY ARCHIVE: a key held in KMS is
// no file, travels with nothing, and needs nowhere apart from the ledger's archives.
func TestALedgerWhoseKeysAreInKMSNeedsNoKeyArchive(t *testing.T) {
	f := newBackupFixture(t, true)

	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("OpenOperatorWith: %v", err)
	}

	id, err := sealing.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}

	err = a.RegisterKMSSealingKey(t.Context(), id, "arn:aws:kms:us-west-2:000000000000:key/1234abcd", "test")

	closeDB()

	if err != nil {
		t.Fatalf("RegisterKMSSealingKey: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "backup")
	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
		"--no-upload"}); err != nil {
		t.Errorf("a backup of a ledger whose keys are all in KMS: %v", err)
	}

	if _, err := deployarchive.Open(t.Context(), dest); err != nil {
		t.Errorf("the ledger's archive does not open: %v", err)
	}

	// ITS ARCHIVE IS STILL NEVER PUT AMONG KEY ARCHIVES: where the packaged key archives
	// are kept refuses it, though it has no key file of its own.
	keys := filepath.Join(t.TempDir(), "sealing-key-backups")
	if err := os.Mkdir(keys, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	old := localSealingKeyBackupDir
	localSealingKeyBackupDir = keys

	t.Cleanup(func() { localSealingKeyBackupDir = old })

	inside := filepath.Join(keys, "ledger")
	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", inside,
		"--no-upload"}); !errors.Is(err, app.ErrKeyArchivePlacement) {
		t.Errorf("a KMS-only ledger's archive inside where key archives are kept: %v, want the refusal", err)
	}

	if _, err := os.Lstat(inside); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused backup wrote %s: %v", inside, err)
	}

	// AND AFTER THE DUMP, for a ledger whose first key, in KMS, was named after the check
	// before it: the archive that names it is judged where it was written.
	if err := os.Rename(dest, inside); err != nil {
		t.Fatalf("move the archive among the key archives: %v", err)
	}

	db, err := openStateAdmin(t.Context(), cfg)
	if err != nil {
		t.Fatalf("openStateAdmin: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	deployment, _, err := state.PeekDeploymentID(cfg.Server.IdentityDir)
	if err != nil {
		t.Fatalf("PeekDeploymentID: %v", err)
	}

	if err := backupSealingKeys(t.Context(), processEnv(), cfg, db, deployment, inside, "", nil); !errors.Is(err,
		app.ErrKeyArchivePlacement) {
		t.Errorf("a KMS-only ledger's archive judged after the dump among the key archives: %v, want the refusal",
			err)
	}
}

// A LEDGER NAMING A KEY HELD WHERE BILLET HOLDS NONE IS NEVER BACKED UP AS THOUGH IT
// NAMED NO KEY FILE: the backup says it cannot tell what to archive.
func TestABackupOfAKeyHeldElsewhereIsRefused(t *testing.T) {
	f := newBackupFixture(t, true)

	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	db, err := openStateAdmin(t.Context(), cfg)
	if err != nil {
		t.Fatalf("openStateAdmin: %v", err)
	}

	err = db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO sealing_keys (id, provider, ref, fingerprint, state,
			created_by, created_at, retired_at) VALUES ('cccccccccccccccccccccccccccccccc', 'vault', 'secret/x', '',
			'current', 'test', '2026-12-01T00:00:00Z', '')`)

		return err
	})

	_ = db.Close()

	if err != nil {
		t.Fatalf("seed a key held elsewhere: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "backup")
	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out", dest,
		"--sealing-keys-to", filepath.Join(t.TempDir(), "keys"), "--no-upload"}); !errors.Is(err,
		app.ErrUnknownProvider) {
		t.Errorf("a backup of a ledger naming a key held elsewhere: %v, want ErrUnknownProvider", err)
	}

	// REFUSED BEFORE THE LEDGER'S ARCHIVE IS WRITTEN, not after.
	if _, err := os.Lstat(dest); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the refused backup wrote %s: %v", dest, err)
	}
}

// stageKeys runs one statement against the ledger of the host at f, as a ledger writer
// would.
func stageKeys(t *testing.T, cfg *config.Config, query string, args ...any) {
	t.Helper()

	db, err := openStateAdmin(t.Context(), cfg)
	if err != nil {
		t.Fatalf("openStateAdmin: %v", err)
	}

	defer func() { _ = db.Close() }()

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), query, args...)

		return err
	}); err != nil {
		t.Fatalf("stage %q: %v", query, err)
	}
}

// A RETIRED KEY A DATA KEY WAS PUT BACK UNDER IS WAITED ON: `billet check` says so,
// never that it wraps nothing, and a backup without its file fails, judged from the
// archived ledger's own data keys.
func TestARetiredKeyStillWrappingADataKeyIsWaitedOn(t *testing.T) {
	f := newBackupFixture(t, true)
	keyID, _ := sealedSecret(t, f, "v")

	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	stageKeys(t, cfg, `UPDATE sealing_keys SET state = 'retired', retired_at = '2026-12-01T00:00:00Z' WHERE id = $1`,
		keyID)

	if err := os.Remove(filepath.Join(sealing.Dir(f.stateDir), sealing.FileName(keyID))); err != nil {
		t.Fatalf("remove the key file: %v", err)
	}

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	var said bytes.Buffer

	reportSealingKeys(t.Context(), cli.Env{Stdout: &said, Stderr: &said}, cfg, a, false)
	closeDB()

	if !strings.Contains(said.String(), "WARN key "+keyID+" (retired) is absent here") ||
		strings.Contains(said.String(), "wraps nothing") {
		t.Errorf("check of a retired key a data key was put back under said:\n%s", said.String())
	}

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out",
		filepath.Join(t.TempDir(), "backup"), "--sealing-keys-to", filepath.Join(t.TempDir(), "keys"),
		"--no-upload"}); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Errorf("a backup without the file of a key a data key still names: %v, want ErrKeyAbsent", err)
	}
}

// A DEPLOYMENT THAT MOVED INTO KMS AND DESTROYED ITS KEY FILE BACKS UP with no key
// archive, under either identity backend: the retired key file wraps nothing.
func TestAKeyFileShreddedAfterAMoveIntoKMSNeedsNoArchive(t *testing.T) {
	f := newBackupFixture(t, true)
	keyID, _ := sealedSecret(t, f, "v")

	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	const inKMS = "cccccccccccccccccccccccccccccccc"

	stageKeys(t, cfg, `UPDATE sealing_keys SET state = 'retired', retired_at = '2026-12-01T00:00:00Z' WHERE id = $1`,
		keyID)
	stageKeys(t, cfg, `INSERT INTO sealing_keys (id, provider, ref, fingerprint, state, created_by, created_at,
		retired_at) VALUES ($1, 'aws-kms', 'arn:aws:kms:us-west-2:000000000000:key/1234abcd', '', 'current', 'test',
		'2026-12-01T00:00:00Z', '')`, inKMS)
	stageKeys(t, cfg, `UPDATE sealing_data_keys SET key_id = $1`, inKMS)

	if err := os.Remove(filepath.Join(sealing.Dir(f.stateDir), sealing.FileName(keyID))); err != nil {
		t.Fatalf("remove the key file: %v", err)
	}

	keys := filepath.Join(t.TempDir(), "keys")
	dest := filepath.Join(t.TempDir(), "backup")

	var out bytes.Buffer

	env := processEnv()
	env.Stdout = &out

	if err := cmdLocalBackup(t.Context(), env, []string{"--config", f.configPath, "--out", dest,
		"--sealing-keys-to", keys, "--no-upload"}); err != nil {
		t.Fatalf("a backup after the key file was shredded: %v\n%s", err, out.String())
	}

	if !strings.Contains(out.String(), "no key archive is needed") ||
		!strings.Contains(out.String(), "retired key "+keyID+" is held by no file here, and wraps nothing") {
		t.Errorf("the backup said:\n%s", out.String())
	}

	if entries, err := os.ReadDir(keys); err == nil && len(entries) != 0 {
		t.Errorf("a key archive was written for keys that wrap nothing: %v", entries)
	}

	stored := *cfg
	server := *cfg.Server
	server.Identity = &config.IdentityConfig{Backend: config.IdentitySSM}
	stored.Server = &server

	db, err := openStateAdmin(t.Context(), cfg)
	if err != nil {
		t.Fatalf("openStateAdmin: %v", err)
	}

	defer func() { _ = db.Close() }()

	if err := backupSealingKeys(t.Context(), processEnv(), &stored, db, f.deployment, dest,
		filepath.Join(t.TempDir(), "keys"), nil); err != nil {
		t.Errorf("the same backup under the store identity backend: %v", err)
	}
}

// A BACKUP OF A LEDGER WHOSE DATA KEY NAMES A KEY IT DOES NOT REGISTER IS REFUSED, as
// `key status` is: no key archive can hold what opens it.
func TestABackupRefusesDangling(t *testing.T) {
	f := newBackupFixture(t, true)
	sealedSecret(t, f, "v")

	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	stageKeys(t, cfg, `INSERT INTO sealing_data_keys (id, domain, owner, key_id, wrapped, created_at) VALUES
		('dddddddddddddddddddddddddddddddd', 'workspace-secrets', 'repository:9', 'ffffffffffffffffffffffffffffffff',
		'x', '2026-12-01T00:00:00Z')`)

	if err := cmdLocalBackup(t.Context(), processEnv(), []string{"--config", f.configPath, "--out",
		filepath.Join(t.TempDir(), "backup"), "--sealing-keys-to", filepath.Join(t.TempDir(), "keys"),
		"--no-upload"}); err == nil || !strings.Contains(err.Error(), "ffffffffffffffffffffffffffffffff") {
		t.Errorf("a backup of a ledger with a data key under an unregistered key: %v, want it refused", err)
	}
}

// A POSTGRESQL BACKUP'S KEYS ARE JUDGED FROM ITS DUMP'S OWN SNAPSHOT, never the live
// ledger's: a retirement after the dump does not let a key the dump still needs be
// left out, and a ledger whose live keys are all held is still refused a key archive
// the dump's ledger needs and this host does not hold.
func TestAPostgresBackupsKeysAreJudgedFromItsDump(t *testing.T) {
	f := newBackupFixture(t, true)
	sealedSecret(t, f, "v")

	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	db, err := openStateAdmin(t.Context(), cfg)
	if err != nil {
		t.Fatalf("openStateAdmin: %v", err)
	}

	defer func() { _ = db.Close() }()

	// THE CONFIG NAMES A POSTGRESQL LEDGER, so the archive holds no SQLite copy and
	// the dump's snapshot is what the keys are judged from.
	stored := *cfg
	server := *cfg.Server
	server.State = &config.StateConfig{Backend: config.StatePostgres}
	stored.Server = &server

	dest := filepath.Join(t.TempDir(), "backup")
	if err := os.Mkdir(dest, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	const gone = "cccccccccccccccccccccccccccccccc"

	k, err := sealing.NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}

	dumped := &pgdump.Dumped{SealingRead: true, SealingKeys: []state.SealingKeyRecord{{ID: gone,
		Provider: "local", Fingerprint: sealing.Fingerprint(f.deployment, gone, k), State: "retired", Wraps: 1}}}

	if err := backupSealingKeys(t.Context(), processEnv(), &stored, db, f.deployment, dest,
		filepath.Join(t.TempDir(), "keys"), dumped); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Errorf("a dump whose ledger needs a key this host does not hold: %v, want ErrKeyAbsent", err)
	}

	dumped.SealingKeys, dumped.SealingDangling = nil, []string{gone}

	if err := backupSealingKeys(t.Context(), processEnv(), &stored, db, f.deployment, dest,
		filepath.Join(t.TempDir(), "keys"), dumped); err == nil || !strings.Contains(err.Error(), gone) {
		t.Errorf("a dump whose data keys name a key it does not register: %v, want it refused", err)
	}
}

// checkSays runs check's sealing report for the host at f and answers what it said.
func checkSays(t *testing.T, cfg *config.Config, skipProbes bool) string {
	t.Helper()

	a, _, closeDB, err := app.OpenOperatorWith(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer closeDB()

	var said bytes.Buffer

	reportSealingKeys(t.Context(), cli.Env{Stdout: &said, Stderr: &said}, cfg, a, skipProbes)

	return said.String()
}

// CHECK ASKS KMS NOTHING WHERE NETWORK PROBES ARE SKIPPED, says a key in KMS was not
// asked, and never that this host holds every key; it says a data key under a key the
// ledger does not register even when it registers none; and a key file it could not
// read is said as unknown, never as one an import mends.
func TestCheckSaysWhatItDidNotAskAndWhatItCouldNotRead(t *testing.T) {
	f := newBackupFixture(t, true)

	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	stageKeys(t, cfg, `INSERT INTO sealing_data_keys (id, domain, owner, key_id, wrapped, created_at) VALUES
		('dddddddddddddddddddddddddddddddd', 'workspace-secrets', 'repository:9', 'ffffffffffffffffffffffffffffffff',
		'x', '2026-12-01T00:00:00Z')`)

	if said := checkSays(t, cfg, true); !strings.Contains(said, "WARN the ledger wraps data keys under 1 keys it "+
		"does not register (ffffffffffffffffffffffffffffffff)") {
		t.Errorf("check of an empty registry with a dangling data key said:\n%s", said)
	}

	stageKeys(t, cfg, `DELETE FROM sealing_data_keys`)

	keyID, _ := sealedSecret(t, f, "v")

	stageKeys(t, cfg, `INSERT INTO sealing_keys (id, provider, ref, fingerprint, state, created_by, created_at,
		retired_at) VALUES ('cccccccccccccccccccccccccccccccc', 'aws-kms',
		'arn:aws:kms:us-west-2:000000000000:key/1234abcd', '', 'retired', 'test', '2026-12-01T00:00:00Z',
		'2026-12-01T00:00:00Z')`)

	// A KEY IN KMS RETIRED AND WRAPPING NOTHING is not one values wait on: unasked, it keeps
	// the summary of the keys they do wait on from nothing.
	const idle = "key cccccccccccccccccccccccccccccccc (retired), held in AWS KMS as " +
		"arn:aws:kms:us-west-2:000000000000:key/1234abcd"

	waitedOn := "this host holds every one of the 1 sealing keys values wait on, of the ledger's 2"

	said := checkSays(t, cfg, true)
	if !strings.Contains(said, idle+", wraps nothing and is not asked: no value waits on it") ||
		strings.Contains(said, "network probes are skipped") || !strings.Contains(said, waitedOn) ||
		strings.Contains(said, "could not be asked") {
		t.Errorf("check with network probes skipped said:\n%s", said)
	}

	// ASKED, IT IS STILL NOT ASKED: nothing waits on it, and its retirement said it may be
	// destroyed. Nothing here can reach KMS, so an ask would be could-not-tell.
	said = checkSays(t, cfg, false)
	if !strings.Contains(said, idle+", wraps nothing and is not asked: no value waits on it") ||
		!strings.Contains(said, waitedOn) || strings.Contains(said, "could not be asked") ||
		!strings.Contains(said, "holds key "+keyID+" (current), fingerprint ") ||
		!strings.Contains(said, "; values wait on it") {
		t.Errorf("check of a retired key in KMS that wraps nothing said:\n%s", said)
	}

	// A DATA KEY PUT BACK UNDER IT makes it one values wait on: it is asked, and the summary
	// is withheld until it answers.
	stageKeys(t, cfg, `INSERT INTO sealing_data_keys (id, domain, owner, key_id, wrapped, created_at) VALUES
		('eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee', 'workspace-secrets', 'repository:8', 'cccccccccccccccccccccccccccccccc',
		'x', '2026-12-01T00:00:00Z')`)

	if said := checkSays(t, cfg, true); strings.Contains(said, "holds every one") ||
		!strings.Contains(said, idle+", not asked: network probes are skipped") ||
		strings.Contains(said, "wraps nothing and is not asked") {
		t.Errorf("check with a waited-on key in KMS unasked claimed every key, or not why it was unasked:\n%s",
			said)
	}

	stageKeys(t, cfg, `DELETE FROM sealing_data_keys WHERE id = 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee'`)

	// A DATA KEY UNDER A KEY THE LEDGER DOES NOT REGISTER withholds the summary: whatever
	// this host holds, something sealed opens nowhere.
	stageKeys(t, cfg, `INSERT INTO sealing_data_keys (id, domain, owner, key_id, wrapped, created_at) VALUES
		('abababababababababababababababab', 'workspace-secrets', 'repository:7', 'ffffffffffffffffffffffffffffffff',
		'x', '2026-12-01T00:00:00Z')`)

	if said := checkSays(t, cfg, true); strings.Contains(said, "holds every one") ||
		!strings.Contains(said, "it does not register") {
		t.Errorf("check with a dangling data key claimed every key:\n%s", said)
	}

	stageKeys(t, cfg, `DELETE FROM sealing_data_keys WHERE id = 'abababababababababababababababab'`)

	if err := os.Chmod(filepath.Join(sealing.Dir(f.stateDir), sealing.FileName(keyID)), 0o640); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	said = checkSays(t, cfg, true)
	if !strings.Contains(said, "WARN key "+keyID+" (current) could not be read here, so whether what is sealed "+
		"under it opens is not known") || strings.Contains(said, "until `billet sealing key import") {
		t.Errorf("check of a key file it could not read said:\n%s", said)
	}
}

// A POSTGRESQL BACKUP JUDGES ITS KEYS FROM WHAT ITS DUMP READ, through the handoff the
// command makes: a key retired, and its file removed, after the dump is still the
// dump's to require.
func TestAPostgresBackupCarriesItsDumpsKeysToTheKeyArchive(t *testing.T) {
	f := newPostgresFixture(t)

	cfg, err := config.Load(f.configPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	keyID, _ := sealedSecret(t, f.backupFixture, "v")

	db, err := openStateAdmin(t.Context(), cfg)
	if err != nil {
		t.Fatalf("openStateAdmin: %v", err)
	}

	defer func() { _ = db.Close() }()

	src, err := ledgerSource(t.Context(), cfg, db)
	if err != nil || src.dump == nil {
		t.Fatalf("ledgerSource: %+v, %v; want a dump", src, err)
	}

	dest := filepath.Join(t.TempDir(), "backup")
	if err := os.Mkdir(dest, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if _, err := src.dump(t.Context(), filepath.Join(dest, "ledger.pgdump")); err != nil {
		t.Fatalf("dump: %v", err)
	}

	if src.dumped == nil || !src.dumped.SealingRead || len(src.dumped.SealingKeys) != 1 ||
		src.dumped.SealingKeys[0].ID != keyID || src.dumped.SealingKeys[0].Wraps != 1 {
		t.Fatalf("what the dump carried to the backup: %+v", src.dumped)
	}

	// AFTER THE DUMP the key is retired, its data key moved away and its file gone:
	// the live ledger no longer needs it, and the dump still does.
	stageKeys(t, cfg, `UPDATE sealing_keys SET state = 'retired', retired_at = '2026-12-01T00:00:00Z'`)
	stageKeys(t, cfg, `DELETE FROM sealing_data_keys`)

	if err := os.Remove(filepath.Join(sealing.Dir(f.stateDir), sealing.FileName(keyID))); err != nil {
		t.Fatalf("remove: %v", err)
	}

	if err := backupSealingKeys(t.Context(), processEnv(), cfg, db, f.deployment, dest,
		filepath.Join(t.TempDir(), "keys"), src.dumped); !errors.Is(err, sealing.ErrKeyAbsent) {
		t.Errorf("a key the dump still needs, retired and gone since: %v, want ErrKeyAbsent", err)
	}
}

// THE CALLERS PASS WHAT THE FUNCTIONS DECIDE FROM: check passes its skip of network
// probes to the sealing report, so a host upgrade's maintenance probe asks KMS nothing,
// and a backup passes what its dump read to the key archive, so a PostgreSQL backup is
// judged from its dump's snapshot. Neither caller can be driven past the point a test
// would observe it, so the call sites are held here.
func TestTheSealingCallersPassWhatTheyDecideFrom(t *testing.T) {
	t.Parallel()

	for file, call := range map[string]string{
		"check.go":       "reportSealingKeys(ctx, env, cfg, a, skipNetworkProbes)",
		"localbackup.go": "backupSealingKeys(ctx, env, cfg, db, deployment, dest, keysTo, src.dumped)",
	} {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}

		if strings.Count(string(body), call) != 1 {
			t.Errorf("%s does not call %s exactly once", file, call)
		}
	}
}

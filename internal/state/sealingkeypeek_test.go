package state

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// unregisteredKey is an id a data key names and the registry does not.
const unregisteredKey = "ffffffffffffffffffffffffffffffff"

// recordSealingKeys writes two keys into the registry of db, as a rotation leaves it.
func recordSealingKeys(t *testing.T, db *DB) []SealingKeyRecord {
	t.Helper()

	want := []SealingKeyRecord{
		{ID: "11111111111111111111111111111111", Provider: "local", Ref: "11111111111111111111111111111111",
			Fingerprint: "aa", State: "previous", Wraps: 2},
		{ID: "22222222222222222222222222222222", Provider: "aws-kms", Ref: "arn:aws:kms:eu-west-1:000000000000:key/x",
			State: "current"},
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, k := range want {
			if err := WriteQueries(tx).InsertSealingKey(t.Context(), ledgerdb.InsertSealingKeyParams{
				ID: k.ID, Provider: k.Provider, Ref: k.Ref, Fingerprint: k.Fingerprint, State: k.State,
				CreatedBy: "test", CreatedAt: "2026-11-30",
			}); err != nil {
				return err
			}
		}

		// TWO DATA KEYS UNDER THE PREVIOUS KEY, which a peek counts, and one under a key
		// the registry does not register, which it names.
		for id, under := range map[string]string{
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": want[0].ID, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb": want[0].ID,
			"cccccccccccccccccccccccccccccccc": unregisteredKey,
		} {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO sealing_data_keys (id, domain, owner, key_id,
				wrapped, created_at) VALUES ($1, 'workspace-secrets', $2, $3, 'x', '2026-11-30')`, id,
				"repository:"+id[:1], under); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("record the keys: %v", err)
	}

	return want
}

// A PEEK OF THE KEY REGISTRY ANSWERS WHAT THE LEDGER RECORDED, on SQLite through a
// read-only file open, and makes no file beside it: a ledger in WAL mode, whose
// read-only open would leave its -wal and -shm behind, is refused untouched, and one
// in rollback mode, as an archive's copy is, is read.
func TestAPeekOfTheKeyRegistryAnswersWhatTheLedgerRecorded(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	want := recordSealingKeys(t, db)

	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	noSidecar := func(when string) {
		t.Helper()

		for _, sidecar := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Lstat(LedgerPath(dir) + sidecar); err == nil {
				t.Errorf("%s, %s is beside the ledger", when, sidecar)
			}
		}
	}

	noSidecar("before the peek")

	if _, _, err := PeekSealingKeys(t.Context(), LedgerPath(dir)); err == nil ||
		!strings.Contains(err.Error(), "WAL mode") {
		t.Errorf("a peek of a ledger in WAL mode: %v, want it refused", err)
	}

	noSidecar("after the refused peek")

	// AS AN ARCHIVE'S COPY IS: in rollback mode.
	rollback, err := sql.Open("sqlite", dsn(LedgerPath(dir)))
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	if _, err := rollback.ExecContext(t.Context(), "PRAGMA journal_mode=DELETE"); err != nil {
		t.Fatalf("rollback mode: %v", err)
	}

	if err := rollback.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	got, dangling, err := PeekSealingKeys(t.Context(), LedgerPath(dir))
	if err != nil || !slices.Equal(got, want) || !slices.Equal(dangling, []string{unregisteredKey}) {
		t.Errorf("PeekSealingKeys = %+v, %v, %v; want %+v and %s", got, dangling, err, want, unregisteredKey)
	}

	noSidecar("after the peek")

	if _, _, err := PeekSealingKeys(t.Context(), LedgerPath(t.TempDir())); err == nil {
		t.Error("a peek of a ledger that is not there answered")
	}

	// NOT THROUGH A LINK: a peek reads only the file it was given.
	linked := filepath.Join(t.TempDir(), "linked.db")
	if err := os.Symlink(LedgerPath(dir), linked); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if _, _, err := PeekSealingKeys(t.Context(), linked); err == nil ||
		!strings.Contains(err.Error(), "billet reads a ledger only from the path it was given") {
		t.Errorf("a peek through a link: %v, want it refused", err)
	}
}

// AND ON POSTGRESQL, through the read-only inspection pool.
func TestAPeekOfAPostgresKeyRegistryAnswersWhatTheLedgerRecorded(t *testing.T) {
	t.Parallel()

	dsn := requirePostgres(t)

	db, err := OpenPostgres(t.Context(), t.TempDir(), dsn)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	want := recordSealingKeys(t, db)

	got, dangling, err := PeekPostgresSealingKeys(t.Context(), dsn)
	if err != nil || !slices.Equal(got, want) || !slices.Equal(dangling, []string{unregisteredKey}) {
		t.Errorf("PeekPostgresSealingKeys = %+v, %v, %v; want %+v and %s", got, dangling, err, want,
			unregisteredKey)
	}

	// THE DUMP'S SNAPSHOT READS THE SAME, AND ONLY FOR A BACKUP: a recovery's copy of
	// the ledger it replaces reads no sealing table.
	for _, c := range []struct {
		name   string
		export func(context.Context, DSN, string, func(LedgerSnapshot) error) error
		read   bool
	}{
		{"a recovery's copy", ExportPostgresSnapshot, false},
		{"a backup's dump", ExportPostgresSnapshotWithSealingKeys, true},
	} {
		var snap LedgerSnapshot

		if err := c.export(t.Context(), dsn, "", func(s LedgerSnapshot) error {
			snap = s

			return nil
		}); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}

		switch {
		case snap.SealingRead != c.read:
			t.Errorf("%s read the sealing keys: %v, want %v", c.name, snap.SealingRead, c.read)
		case c.read && (!slices.Equal(snap.SealingKeys, want) || !slices.Equal(snap.SealingDangling,
			[]string{unregisteredKey})):
			t.Errorf("%s read %+v and %v; want %+v and %s", c.name, snap.SealingKeys, snap.SealingDangling, want,
				unregisteredKey)
		case !c.read && len(snap.SealingKeys) != 0:
			t.Errorf("%s carried keys it did not read: %+v", c.name, snap.SealingKeys)
		}
	}
}

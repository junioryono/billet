package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"

	"github.com/junioryono/billet/internal/regularfile"
)

// SecretKeyRecord is what the ledger's registry of workspace secrets' keys says of one
// key (#1008): its id, the fingerprint recorded when it was named, and its state.
type SecretKeyRecord struct {
	ID          string
	Fingerprint string
	State       string
}

// PeekSecretKeys reads the registry of a SQLite ledger FILE without opening it as
// anything that creates, locks, claims, migrates or writes (mode=ro at the VFS and
// query_only, as the inspection open is, and never immutable=1): what a restore
// compares the keys it installs against, before the restored ledger's first start,
// which an operator's open would already have changed (it raises the release
// watermark), and what a backup archives keys for, read from the copy it archived.
// The file must exist and carry the registry; a ledger of an older schema is
// refused, as a query against a table it lacks.
func PeekSecretKeys(ctx context.Context, dbPath string) ([]SecretKeyRecord, error) {
	if err := requireRegularFile(dbPath); err != nil {
		return nil, err
	}

	// NOT A LEDGER IN WAL MODE: a read-only open of one makes its -wal and -shm and
	// cannot remove them, and made by root beside the service account's ledger they
	// keep the service account from opening it (measured 2026-11-30). The files a peek
	// is for, an archive's copy and the ledger a restore put back from one, are in
	// rollback mode until a control plane first opens them.
	if wal, err := walMode(dbPath); err != nil || wal {
		if err == nil {
			err = errors.New("it is in WAL mode, so it is read through an open, never peeked")
		}

		return nil, fmt.Errorf("state: peek %s: %w", dbPath, err)
	}

	db, err := sql.Open("sqlite", dsnWith(dbPath, map[string]string{"mode": "ro"}, "busy_timeout(2000)",
		"query_only(ON)", "foreign_keys(ON)"))
	if err != nil {
		return nil, fmt.Errorf("state: open %s to read its secret keys: %w", dbPath, err)
	}

	defer func() { _ = db.Close() }()

	return listSecretKeys(ctx, db)
}

// PeekPostgresSecretKeys is PeekSecretKeys for a PostgreSQL ledger: on the inspection
// pool, in one read-only transaction.
func PeekPostgresSecretKeys(ctx context.Context, dsn DSN) ([]SecretKeyRecord, error) {
	var out []SecretKeyRecord

	err := peekPostgres(ctx, dsn, func(_ *postgresBackend, tx *sql.Tx) error {
		rows, err := listSecretKeys(ctx, tx)
		out = rows

		return err
	})

	return out, err
}

func listSecretKeys(ctx context.Context, q Querier) ([]SecretKeyRecord, error) {
	rows, err := ReadQueries(q).ListSecretKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("state: read the ledger's secret keys: %w", err)
	}

	out := make([]SecretKeyRecord, 0, len(rows))
	for i := range rows {
		out = append(out, SecretKeyRecord{ID: rows[i].ID, Fingerprint: rows[i].Fingerprint, State: rows[i].State})
	}

	return out, nil
}

// walMode reports whether the SQLite file at path is in WAL mode: its header's read
// and write versions (bytes 18 and 19) are 2 in WAL mode and 1 in rollback mode.
func walMode(path string) (bool, error) {
	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if err != nil {
		return false, err
	}

	defer func() { _ = f.Close() }()

	var header [20]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return false, fmt.Errorf("read its header: %w", err)
	}

	return header[18] == 2 || header[19] == 2, nil
}

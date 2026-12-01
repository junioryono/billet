package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/state/ledgerdb"
)

// SealingKeyRecord is what the ledger's registry of sealing keys says of one
// key (#1024): its id, the fingerprint recorded when it was named, and its state.
type SealingKeyRecord struct {
	ID          string
	Provider    string
	Ref         string
	Fingerprint string
	State       string
	// Wraps is how many data keys the ledger holds wrapped under the key.
	Wraps int
}

// UseOf is each registered key's count of data keys from counts, and the ids counts
// name that rows do not register, sorted.
func UseOf(rows []ledgerdb.SealingKey, counts []ledgerdb.CountDataKeysByKeyRow) (map[string]int, []string) {
	registered := make(map[string]bool, len(rows))
	for i := range rows {
		registered[rows[i].ID] = true
	}

	wraps := make(map[string]int, len(counts))

	var dangling []string

	for i := range counts {
		if registered[counts[i].KeyID] {
			wraps[counts[i].KeyID] = int(counts[i].Wraps)
		} else {
			dangling = append(dangling, counts[i].KeyID)
		}
	}

	slices.Sort(dangling)

	return wraps, dangling
}

// PeekSealingKeys reads the registry of a SQLite ledger FILE without opening it as
// anything that creates, locks, claims, migrates or writes (mode=ro at the VFS and
// query_only, as the inspection open is, and never immutable=1): what a restore
// compares the keys it installs against, before the restored ledger's first start,
// which an operator's open would already have changed (it raises the release
// watermark), and what a backup archives keys for, read from the copy it archived.
// The file must exist and carry the registry; a ledger of an older schema is
// refused, as a query against a table it lacks.
//
// It answers too the ids data keys name and the registry does not register.
func PeekSealingKeys(ctx context.Context, dbPath string) ([]SealingKeyRecord, []string, error) {
	if err := requireRegularFile(dbPath); err != nil {
		return nil, nil, err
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

		return nil, nil, fmt.Errorf("state: peek %s: %w", dbPath, err)
	}

	db, err := sql.Open("sqlite", dsnWith(dbPath, map[string]string{"mode": "ro"}, "busy_timeout(2000)",
		"query_only(ON)", "foreign_keys(ON)"))
	if err != nil {
		return nil, nil, fmt.Errorf("state: open %s to read its secret keys: %w", dbPath, err)
	}

	defer func() { _ = db.Close() }()

	return listSealingKeys(ctx, db)
}

// PeekPostgresSealingKeys is PeekSealingKeys for a PostgreSQL ledger: on the inspection
// pool, in one read-only transaction.
func PeekPostgresSealingKeys(ctx context.Context, dsn DSN) ([]SealingKeyRecord, []string, error) {
	var (
		out      []SealingKeyRecord
		dangling []string
	)

	err := peekPostgres(ctx, dsn, func(_ *postgresBackend, tx *sql.Tx) error {
		var err error

		out, dangling, err = listSealingKeys(ctx, tx)

		return err
	})

	return out, dangling, err
}

// listSealingKeys reads the counts before the registry, for SealingKeysInUse's reason.
func listSealingKeys(ctx context.Context, q Querier) ([]SealingKeyRecord, []string, error) {
	counts, err := ReadQueries(q).CountDataKeysByKey(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("state: count the ledger's data keys: %w", err)
	}

	rows, err := ReadQueries(q).ListSealingKeys(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("state: read the ledger's secret keys: %w", err)
	}

	wraps, dangling := UseOf(rows, counts)

	out := make([]SealingKeyRecord, 0, len(rows))
	for i := range rows {
		out = append(out, SealingKeyRecord{ID: rows[i].ID, Provider: rows[i].Provider, Ref: rows[i].Ref,
			Fingerprint: rows[i].Fingerprint, State: rows[i].State, Wraps: wraps[rows[i].ID]})
	}

	return out, dangling, nil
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

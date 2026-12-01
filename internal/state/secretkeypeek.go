package state

import (
	"context"
	"database/sql"
	"fmt"
)

// SecretKeyRecord is what the ledger's registry of workspace secrets' keys says of one
// key (#1008): its id, the fingerprint recorded when it was named, and its state.
type SecretKeyRecord struct {
	ID          string
	Fingerprint string
	State       string
}

// PeekSecretKeys reads the registry of a SQLite ledger FILE without opening it as
// anything that creates, locks, claims, migrates or writes: what a restore compares the
// keys it installs against, before the restored ledger's first start, which an
// operator's open would already have changed (it raises the release watermark). The
// file must exist and carry the registry; a ledger of an older schema is refused, as
// a query against a table it lacks.
func PeekSecretKeys(ctx context.Context, dbPath string) ([]SecretKeyRecord, error) {
	if err := requireRegularFile(dbPath); err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", dsn(dbPath, "busy_timeout(2000)", "query_only(ON)", "foreign_keys(ON)"))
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

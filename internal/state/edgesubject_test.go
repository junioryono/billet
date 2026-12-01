package state

import (
	"database/sql"
	"strings"
	"testing"
)

// A SESSION WHOSE SUBJECT IS LONGER THAN AN ISSUER MAY MAKE ONE IS GONE once the
// ledger moves to migration 89, so the subject indexes it makes can be built
// (PostgreSQL bounds an index entry); every other session stays as it was.
func TestTheSubjectIndexesDropOnlyOverlongSubjects(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	rewindNewest(t, db)

	for id, subject := range map[string]string{
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": strings.Repeat("s", 255),
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb": strings.Repeat("s", 256),
	} {
		if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `INSERT INTO edge_sessions (session_id, token_hash, csrf_hash, kind,
				issuer, subject, created_at, expires_at) VALUES (?, ?, ?, 'oidc', 'https://issuer.example', ?,
				'2026-12-01T09:00:00Z', '2026-12-01T21:00:00Z')`, id, id+id, id+id+"c", subject)

			return err
		}); err != nil {
			t.Fatalf("write the session of a %d-character subject: %v", len(subject), err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open the rewound ledger: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var kept []int
	if err := db.View(t.Context(), func(tx Querier) error {
		rows, err := tx.QueryContext(t.Context(), `SELECT length(subject) FROM edge_sessions ORDER BY session_id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n int
			if err := rows.Scan(&n); err != nil {
				return err
			}
			kept = append(kept, n)
		}

		return rows.Err()
	}); err != nil {
		t.Fatalf("read the sessions: %v", err)
	}
	if len(kept) != 1 || kept[0] != 255 {
		t.Errorf("the sessions kept have subjects of %v characters; want the 255-character one alone", kept)
	}
}

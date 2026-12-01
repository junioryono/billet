package state

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// edgeGitHubLinksVersion is the migration that indexes a person's sessions by
// their issuer and subject.
const edgeGitHubLinksVersion = 93

// A SESSION WHOSE SUBJECT OR ISSUER IS LONGER THAN 255 CHARACTERS IS GONE once the
// ledger moves to the migration that indexes them, so the indexes can be built
// (PostgreSQL bounds an index entry); every other session stays as it was.
func TestTheSubjectIndexesDropOnlyOverlongSubjects(t *testing.T) {
	t.Parallel()

	// THE FIXTURE IS WRITTEN JUST BEFORE THAT MIGRATION, never after: once another
	// follows it, rewindNewest takes that one back instead, and this test must be
	// taught to take both.
	if newestMigration != edgeGitHubLinksVersion+1 {
		t.Fatalf("the newest migration is %d, not %d, the one after %d which this test rewinds across; teach it "+
			"the migrations after", newestMigration, edgeGitHubLinksVersion+1, edgeGitHubLinksVersion)
	}

	dir := t.TempDir()
	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	rewindNewest(t, db)

	// AND MIGRATION 93 ITSELF, which rewindNewest no longer takes back.
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, stmt := range undoEdgeGitHubLinks {
			if _, err := tx.ExecContext(t.Context(), stmt); err != nil {
				return fmt.Errorf("%s: %w", stmt, err)
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("rewind to version %d: %v", edgeGitHubLinksVersion-1, err)
	}

	for id, who := range map[string][2]string{
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa": {"https://issuer.example", strings.Repeat("é", 255)},
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb": {"https://issuer.example", strings.Repeat("s", 256)},
		"cccccccccccccccccccccccccccccccc": {"https://issuer.example/" + strings.Repeat("r", 233), "u-1"},
	} {
		issuer, subject := who[0], who[1]
		if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `INSERT INTO edge_sessions (session_id, token_hash, csrf_hash, kind,
				issuer, subject, created_at, expires_at) VALUES (?, ?, ?, 'oidc', ?, ?,
				'2026-12-01T09:00:00Z', '2026-12-01T21:00:00Z')`, id, id+id, id+id+"c", issuer, subject)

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
		t.Errorf("the sessions kept have subjects of %v characters; want the 255-character one alone, the "+
			"256-character subject and the 256-character issuer gone", kept)
	}
}

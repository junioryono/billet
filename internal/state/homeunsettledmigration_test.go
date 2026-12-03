package state

import (
	"database/sql"
	"testing"
)

// MIGRATION 113 MARKS A WORKSPACE STOPPED BEFORE IT, WHOSE CONVERSATION IS KEPT IN A HOME, TOO
// OLD (#1316): a billet before it stopped every VMM without settling the home, so a resume of
// that conversation says so; a workspace still open, or one whose conversation was never
// kept in a home, is left as it was.
func TestMigration113MarksTheStoppedHoldersOfAHomeTooOld(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dir := t.TempDir()

	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	rewindNewest(t, db)

	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		for _, row := range []struct{ id, state, home string }{
			{"stopped-kept", "destroyed", "cephfs"},
			{"failed-kept", "failed", "efs:us-west-2/fs-0123456789abcdef0"},
			{"running-kept", "running", "cephfs"},
			{"stopped-on-its-disk", "destroyed", ""},
		} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO workspaces (id, owner, organisation, repository, name, `+
				`golden_id, volume, state, created_at, updated_at, conversation_home) VALUES (?, 'octocat', 'acme', `+
				`'acme/web', ?, 'g', 'v', ?, '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z', ?)`,
				row.id, row.id, row.state, row.home); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("seed the workspaces: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open again, applying 113: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	want := map[string]string{"stopped-kept": "too_old", "failed-kept": "too_old", "running-kept": "",
		"stopped-on-its-disk": ""}

	if err := db.View(ctx, func(tx Querier) error {
		for id, wantWhy := range want {
			var got string
			if err := tx.QueryRowContext(ctx, `SELECT home_unsettled FROM workspaces WHERE id = ?`, id).
				Scan(&got); err != nil {
				return err
			}

			if got != wantWhy {
				t.Errorf("workspace %s's home_unsettled is %q after 113, want %q", id, got, wantWhy)
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("read the workspaces: %v", err)
	}
}

package state

import (
	"database/sql"
	"slices"
	"testing"
)

// MIGRATION 113 MARKS A WORKSPACE WHOSE LAST VMM WAS STOPPED BEFORE IT, AND WHOSE CONVERSATION
// IS KEPT IN A HOME, TOO OLD (#1316): a billet before it stopped every VMM without settling the
// home, so a resume of that conversation says so, whatever state the workspace is in; one
// whose VMM still runs, or whose conversation was never kept in a home, is left as it was.
func TestMigration113MarksTheStoppedHoldersOfAHomeTooOld(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dir := t.TempDir()

	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// AT 112, JUST BEFORE THE MIGRATION UNDER TEST: rewindNewest takes back the newest (124),
	// and this takes back 122 through 114 and 113 itself, which the open below applies again.
	rewindNewest(t, db)

	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		for _, stmt := range slices.Concat(undoScheduleRunAgentRestarts, undoWorkspaceHomePersistRefusal, undoApplicationEvents, undoNodeOwnAddress, undoGoldenComponents, undoWorkspaceSchedules, undoWorkspaceShares, undoApplicationEmbedOrigins, undoGoldenApplication, undoGoldenNetwork,
			undoWorkspaceHomeUnsettled) {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("rewind to version 112: %v", err)
	}

	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		// RESUMES WHOSE LAUNCH ANSWERS WERE LOST: their home only as the resume's.
		for _, id := range []string{"resume-lost-gone", "resume-lost-refused", "resume-never-launched"} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO workspaces (id, owner, organisation, repository, name, `+
				`golden_id, volume, state, created_at, updated_at, resume_home) VALUES (?, 'octocat', 'acme', `+
				`'acme/web', ?, 'g', 'v', 'needs_recovery', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z', `+
				`'cephfs')`, id, id); err != nil {
				return err
			}
		}

		for _, row := range []struct{ id, state, home string }{
			{"stopped-kept", "destroyed", "cephfs"},
			{"failed-kept", "failed", "efs:us-west-2/fs-0123456789abcdef0"},
			{"suspended-kept", "suspended", "cephfs"},
			{"recovery-kept", "needs_recovery", "cephfs"},
			{"destroying-kept", "destroying", "cephfs"},
			{"recovery-still-charged", "needs_recovery", "cephfs"},
			{"resume-placed", "resuming", "cephfs"},
			{"resume-launching", "resuming", "cephfs"},
			{"stopping-kept", "destroying", "cephfs"},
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

		// EACH VMM: gone or refused for those stopped, charged for those still running.
		// LAUNCHED_AT IS WHEN ITS LAUNCH WAS ASKED, empty for one never asked.
		for _, cmp := range []struct{ id, workspace, phase string }{
			{"c-stopped", "stopped-kept", "gone"},
			{"c-recovery", "recovery-kept", "gone"},
			{"c-destroying", "destroying-kept", "refused"},
			{"c-charged", "recovery-still-charged", "running"},
			{"c-source", "resume-placed", "gone"},
			{"c-placed", "resume-placed", "placed"},
			{"c-launching", "resume-launching", "launching"},
			{"c-stopping", "stopping-kept", "stopping"},
			{"c-resume-gone", "resume-lost-gone", "gone"},
			{"c-resume-refused", "resume-lost-refused", "refused"},
			{"c-resume-never", "resume-never-launched", "gone"},
			{"c-disk", "stopped-on-its-disk", "gone"},
			{"c-running-old", "running-kept", "gone"},
			{"c-running", "running-kept", "running"},
		} {
			launched := "2026-12-01T00:01:00Z"
			if cmp.id == "c-resume-never" {
				launched = ""
			}

			if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_computes (id, kind, node, provider, vcpu, memory, `+
				`phase, created_at, workspace_id, launched_at) VALUES (?, 'workspace', 'n1', 'firecracker', 2, 4096, `+
				`?, '2026-12-01T00:00:00Z', ?, ?)`, cmp.id, cmp.phase, cmp.workspace, launched); err != nil {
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

	want := map[string]string{"stopped-kept": "too_old", "failed-kept": "too_old", "suspended-kept": "too_old",
		"recovery-kept": "too_old", "destroying-kept": "too_old", "recovery-still-charged": "", "resume-placed": "too_old", "resume-launching": "", "stopping-kept": "",
		"resume-lost-gone": "too_old", "resume-lost-refused": "", "resume-never-launched": "", "running-kept": "",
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

package state

import (
	"database/sql"
	"fmt"
	"slices"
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

	// THE FIXTURE IS WRITTEN JUST BEFORE THAT MIGRATION, never after: rewindNewest takes
	// back the newest (124, browser_keepalive), and this test takes back the rest (123,
	// schedule_run_agent_restarts, 122, workspace_home_persist_refusal, 121, application_events, 120, node_own_address,
	// 119, golden_components, 118,
	// workspace_schedules, 117,
	// workspace_shares, 116,
	// application_embed_origins, 115, golden_application, 114, golden_network, 113,
	// workspace_home_unsettled, 112, workspace_compute_homes, 111,
	// node_upgrade_claims, 110,
	// efs_home_probes, 109,
	// workspace_conversation, 108, kept_assignments, 107, workspace_forks, 106,
	// workspace_clone, 105,
	// browser_live_views, 104,
	// efs_homes, 103,
	// workspace_removal_guard, 102, browser_contexts, 101, browser_sessions, 100,
	// workspace_secrets_refusal, 99,
	// workspace_secret_sources, 98, applications, 97, workspace_token_refusal, 96,
	// workspace_destroy_proofs, 95, workspace_secrets, 94, workspace_suspends, and 93
	// itself), and must be taught any migration after those.
	if newestMigration != edgeGitHubLinksVersion+31 {
		t.Fatalf("the newest migration is %d, not %d which this test rewinds across; teach it the migrations "+
			"after", newestMigration, edgeGitHubLinksVersion+31)
	}

	dir := t.TempDir()
	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	rewindNewest(t, db)

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, stmt := range slices.Concat(undoScheduleRunAgentRestarts, undoWorkspaceHomePersistRefusal, undoApplicationEvents, undoNodeOwnAddress, undoGoldenComponents, undoWorkspaceSchedules, undoWorkspaceShares, undoApplicationEmbedOrigins, undoGoldenApplication, undoGoldenNetwork, undoWorkspaceHomeUnsettled, undoWorkspaceComputeHomes, undoNodeUpgradeClaims, undoEFSHomeProbes, undoWorkspaceConversation, undoKeptAssignments, undoWorkspaceForks, undoWorkspaceClone, undoBrowserLiveViews, undoEFSHomes, undoWorkspaceRemovalGuard, undoBrowserContexts, undoBrowserSessions, undoWorkspaceSecretsRefusal, undoWorkspaceSecretSources, undoApplications, undoWorkspaceTokenRefusal, undoWorkspaceDestroyProofs, undoWorkspaceSecrets, undoWorkspaceSuspends, undoEdgeGitHubLinks) {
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

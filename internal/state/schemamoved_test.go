package state

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// newestMigration is the version rewindNewest takes back off a ledger.
const newestMigration = 124

// undoBrowserKeepAlive is what migration 124 added, taken back with its record; each
// table's indexes go with it.
var undoBrowserKeepAlive = []string{
	`ALTER TABLE browser_sessions DROP COLUMN keep_alive_run`,
	`DROP TABLE browser_keepalive_runs`,
	`DROP TABLE browser_keepalive_schedules`,
	`DELETE FROM schema_migrations WHERE version = 124`,
}

// undoScheduleRunAgentRestarts is what migration 123 added, taken back with its record.
var undoScheduleRunAgentRestarts = []string{
	`ALTER TABLE workspace_schedule_runs DROP COLUMN agent_owner_start_request`,
	`ALTER TABLE workspace_schedule_runs DROP COLUMN agent_owner_starts`,
	`ALTER TABLE workspace_schedule_runs DROP COLUMN agent_restarts`,
	`DELETE FROM schema_migrations WHERE version = 123`,
}

// undoWorkspaceHomePersistRefusal is what migration 122 added, taken back with its record.
var undoWorkspaceHomePersistRefusal = []string{
	`ALTER TABLE workspaces DROP COLUMN home_persist_refusal`,
	`DELETE FROM schema_migrations WHERE version = 122`,
}

// undoApplicationEvents is what migration 121 added, taken back with its record; each
// table's indexes go with it.
var undoApplicationEvents = []string{
	`ALTER TABLE browser_live_views DROP COLUMN opened_at`,
	`DROP TABLE application_webhook_deliveries`,
	`DROP TABLE application_webhooks`,
	`DROP TABLE application_event_log`,
	`ALTER TABLE applications DROP COLUMN event_seq`,
	`DELETE FROM schema_migrations WHERE version = 121`,
}

// undoNodeOwnAddress is what migration 120 added, taken back with its record.
var undoNodeOwnAddress = []string{
	`ALTER TABLE nodes DROP COLUMN own_address`,
	`DELETE FROM schema_migrations WHERE version = 120`,
}

// undoGoldenComponents is what migration 119 added, taken back with its record.
var undoGoldenComponents = []string{
	`ALTER TABLE goldens DROP COLUMN components`,
	`DELETE FROM schema_migrations WHERE version = 119`,
}

// undoWorkspaceSchedules is what migration 118 added, taken back with its record; each
// table's indexes go with it.
var undoWorkspaceSchedules = []string{
	`DROP TABLE workspace_tasks`,
	`DROP TABLE workspace_schedule_runs`,
	`DROP TABLE workspace_schedules`,
	`DELETE FROM schema_migrations WHERE version = 118`,
}

// undoWorkspaceShares is what migration 117 added, taken back with its record.
var undoWorkspaceShares = []string{
	`DROP INDEX workspace_share_events_workspace_idx`,
	`DROP TABLE workspace_share_events`,
	`DROP INDEX workspace_shares_grantee_idx`,
	`DROP TABLE workspace_shares`,
	`DELETE FROM schema_migrations WHERE version = 117`,
}

// undoApplicationEmbedOrigins is what migration 116 added, taken back with its record.
var undoApplicationEmbedOrigins = []string{
	`ALTER TABLE applications DROP COLUMN embed_origins`,
	`DELETE FROM schema_migrations WHERE version = 116`,
}

// undoGoldenApplication is what migration 115 added, taken back with its record.
var undoGoldenApplication = []string{
	`ALTER TABLE goldens DROP COLUMN application_digest`,
	`ALTER TABLE goldens DROP COLUMN application_commit`,
	`ALTER TABLE goldens DROP COLUMN application`,
	`DELETE FROM schema_migrations WHERE version = 115`,
}

// undoGoldenNetwork is what migration 114 added, taken back with its record.
var undoGoldenNetwork = []string{
	`ALTER TABLE goldens DROP COLUMN network`,
	`DELETE FROM schema_migrations WHERE version = 114`,
}

// undoWorkspaceHomeUnsettled is what migration 113 added, taken back with its record.
var undoWorkspaceHomeUnsettled = []string{
	`ALTER TABLE workspaces DROP COLUMN home_unsettled`,
	`DELETE FROM schema_migrations WHERE version = 113`,
}

// undoWorkspaceComputeHomes is what migration 112 added, taken back with its record.
var undoWorkspaceComputeHomes = []string{
	`DROP TABLE workspace_compute_homes`,
	`DELETE FROM schema_migrations WHERE version = 112`,
}

// undoNodeUpgradeClaims is what migration 111 added, taken back with its record.
var undoNodeUpgradeClaims = []string{
	`ALTER TABLE nodes DROP COLUMN upgrade_claim_epoch`,
	`ALTER TABLE nodes DROP COLUMN upgrade_claim`,
	`DELETE FROM schema_migrations WHERE version = 111`,
}

// undoEFSHomeProbes is what migration 110 added, taken back with its record.
var undoEFSHomeProbes = []string{
	`DROP TABLE efs_home_probes`,
	`DELETE FROM schema_migrations WHERE version = 110`,
}

// undoWorkspaceConversation is what migration 109 added, taken back with its record: its
// indexes before the columns they index.
var undoWorkspaceConversation = []string{
	`DROP INDEX workspaces_open_conversation_idx`,
	`DROP INDEX workspaces_conversation_idx`,
	`ALTER TABLE workspaces DROP COLUMN conversation_home`,
	`ALTER TABLE workspaces DROP COLUMN resume_home`,
	`ALTER TABLE workspaces DROP COLUMN conversation`,
	`ALTER TABLE workspaces DROP COLUMN conversation_resumed`,
	`ALTER TABLE workspaces DROP COLUMN checkout_branch`,
	`DELETE FROM schema_migrations WHERE version = 109`,
}

// undoKeptAssignments is what migration 108 added, taken back with its record.
var undoKeptAssignments = []string{
	`DROP TABLE kept_assignments`,
	`DELETE FROM schema_migrations WHERE version = 108`,
}

// undoWorkspaceForks is what migration 107 added, taken back with its record.
var undoWorkspaceForks = []string{
	`ALTER TABLE nodes DROP COLUMN forks_workspaces`,
	`DELETE FROM schema_migrations WHERE version = 107`,
}

// undoWorkspaceClone is what migration 106 added, taken back with its record.
var undoWorkspaceClone = []string{
	`ALTER TABLE workspaces DROP COLUMN ref`,
	`ALTER TABLE workspaces DROP COLUMN clone_state`,
	`ALTER TABLE workspaces DROP COLUMN clone_refusal`,
	`DELETE FROM schema_migrations WHERE version = 106`,
}

// undoBrowserLiveViews is what migration 105 added, taken back with its record. Dropping
// a table drops its indexes.
var undoBrowserLiveViews = []string{
	`DROP TABLE browser_live_views`,
	`DELETE FROM schema_migrations WHERE version = 105`,
}

// undoEFSHomes is what migration 104 added, taken back with its record. Dropping a table
// drops its indexes.
var undoEFSHomes = []string{
	`DROP TABLE efs_home_access_points`,
	`DROP TABLE efs_home_owners`,
	`DELETE FROM schema_migrations WHERE version = 104`,
}

// undoWorkspaceRemovalGuard is what migration 103 added, taken back with its record.
var undoWorkspaceRemovalGuard = []string{
	`ALTER TABLE workspaces DROP COLUMN request_guarded`,
	`ALTER TABLE workspaces DROP COLUMN removal_refusal`,
	`DELETE FROM schema_migrations WHERE version = 103`,
}

// undoBrowserContexts is what migration 102 added, taken back with its record: its two
// tables, with their indexes, and the columns and index it put on browser_sessions.
var undoBrowserContexts = []string{
	`DROP INDEX browser_sessions_context_idx`,
	`ALTER TABLE browser_sessions DROP COLUMN from_version`,
	`ALTER TABLE browser_sessions DROP COLUMN persist`,
	`DROP TABLE browser_context_versions`,
	`DROP TABLE browser_contexts`,
	`DELETE FROM schema_migrations WHERE version = 102`,
}

// undoBrowserSessions is what migration 101 added, taken back with its record: its
// table, with its indexes, and the columns it put on goldens and nodes.
var undoBrowserSessions = []string{
	`DROP TABLE browser_sessions`,
	`ALTER TABLE goldens DROP COLUMN kind`,
	`ALTER TABLE nodes DROP COLUMN runs_browsers`,
	`DELETE FROM schema_migrations WHERE version = 101`,
}

// undoWorkspaceSecretsRefusal is what migration 100 added, taken back with its record.
var undoWorkspaceSecretsRefusal = []string{
	`ALTER TABLE workspaces DROP COLUMN secrets_refusal`,
	`DELETE FROM schema_migrations WHERE version = 100`,
}

// undoWorkspaceSecretSources is what migration 99 added, taken back with its record:
// its table, with its index, and the index it put on migration 95's table.
var undoWorkspaceSecretSources = []string{
	`DROP TABLE workspace_secret_sources`,
	`DROP INDEX workspace_secrets_source_idx`,
	`DELETE FROM schema_migrations WHERE version = 99`,
}

// undoApplications is what migration 98 added, taken back with its record. Dropping
// a table drops its indexes.
var undoApplications = []string{
	`DROP TABLE application_events`,
	`DROP TABLE application_keys`,
	`DROP TABLE applications`,
	`DELETE FROM schema_migrations WHERE version = 98`,
}

// undoWorkspaceTokenRefusal is what migration 97 added, taken back with its record.
var undoWorkspaceTokenRefusal = []string{
	`ALTER TABLE workspaces DROP COLUMN token_refusal`,
	`DELETE FROM schema_migrations WHERE version = 97`,
}

// undoWorkspaceDestroyProofs is what migration 96 added, taken back with its record.
// Dropping a table drops its indexes.
var undoWorkspaceDestroyProofs = []string{
	`DROP TABLE workspace_destroy_proofs`,
	`DROP TABLE lost_workspace_stores`,
	`DROP TABLE workspace_dispatches`,
	`DELETE FROM schema_migrations WHERE version = 96`,
}

// undoWorkspaceSecrets is what migration 95 added, taken back with its record.
// Dropping a table drops its indexes.
var undoWorkspaceSecrets = []string{
	`DROP TABLE workspace_secrets`,
	`DROP TABLE workspace_secret_repositories`,
	`DROP TABLE workspace_secret_events`,
	`DELETE FROM schema_migrations WHERE version = 95`,
}

// undoWorkspaceSuspends is what migration 94 added, taken back with its record.
var undoWorkspaceSuspends = []string{
	`ALTER TABLE nodes DROP COLUMN suspends_workspaces`,
	`DELETE FROM schema_migrations WHERE version = 94`,
}

// undoEdgeGitHubLinks is what migration 93 added, taken back with its record: the
// index first, since it names the table.
var undoEdgeGitHubLinks = []string{
	`DROP INDEX edge_github_links_github_idx`,
	`DROP TABLE edge_github_links`,
	`DROP INDEX edge_sessions_subject_created_idx`,
	`DROP INDEX edge_sessions_subject_idx`,
	`ALTER TABLE edge_sessions DROP COLUMN link_version`,
	`ALTER TABLE edge_sessions DROP COLUMN by_assertion`,
	`ALTER TABLE edge_sessions DROP COLUMN linked_login`,
	`ALTER TABLE edge_sessions DROP COLUMN linked_id`,
	`DELETE FROM schema_migrations WHERE version = 93`,
}

// undoWorkspaceNetwork is what migration 91 added, taken back with its record.
var undoWorkspaceNetwork = []string{
	`ALTER TABLE workspaces DROP COLUMN network`,
	`DELETE FROM schema_migrations WHERE version = 91`,
}

// undoSealing is what migration 90 added, taken back with its record. Dropping a
// table drops its indexes.
var undoSealing = []string{
	`DROP TABLE sealing_keys`,
	`DROP TABLE sealing_data_keys`,
	`DROP TABLE sealing_events`,
	`DELETE FROM schema_migrations WHERE version = 90`,
}

// undoNodeMemoryGuard is what migration 89 added, taken back with its record.
var undoNodeMemoryGuard = []string{
	`ALTER TABLE nodes DROP COLUMN memory_guard_max_full_centi`,
	`ALTER TABLE nodes DROP COLUMN memory_guard_min_available`,
	`DELETE FROM schema_migrations WHERE version = 89`,
}

// undoEdgeTokens is what migration 92 added, taken back with its record: the
// indexes first, since they name the table.
var undoEdgeTokens = []string{
	`DROP INDEX edge_token_retired_token_idx`,
	`DROP TABLE edge_token_retired`,
	`DROP INDEX edge_tokens_expires_idx`,
	`DROP INDEX edge_tokens_ended_idx`,
	`DROP TABLE edge_tokens`,
	`DELETE FROM schema_migrations WHERE version = 92`,
}

// undoWorkspaceOwnerIDs is what migration 88 added, taken back with its record.
var undoWorkspaceOwnerIDs = []string{
	`ALTER TABLE goldens DROP COLUMN repository_id`,
	`ALTER TABLE workspaces DROP COLUMN repository_id`,
	`ALTER TABLE workspaces DROP COLUMN organisation_id`,
	`ALTER TABLE workspaces DROP COLUMN owner_id`,
	`DELETE FROM schema_migrations WHERE version = 88`,
}

// undoEdgeSessions is what migration 87 added, taken back with its record: the
// indexes first, since they name the table.
var undoEdgeSessions = []string{
	`DROP INDEX edge_sessions_expires_idx`,
	`DROP INDEX edge_sessions_ended_idx`,
	`DROP TABLE edge_sessions`,
	`DELETE FROM schema_migrations WHERE version = 87`,
}

// undoWorkspaces is what migration 86 added, taken back with its record. Dropping
// a table drops its indexes.
var undoWorkspaces = []string{
	`DROP TABLE workspaces`,
	`DROP TABLE workspace_computes`,
	`DROP TABLE workspace_generations`,
	`DROP TABLE goldens`,
	`DROP TABLE golden_copies`,
	`DROP TABLE workspace_views`,
	`DROP TABLE node_fingerprints`,
	`ALTER TABLE nodes DROP COLUMN golden_store`,
	`ALTER TABLE nodes DROP COLUMN builds_goldens`,
	`ALTER TABLE nodes DROP COLUMN runs_workspaces`,
	`DELETE FROM schema_migrations WHERE version = 86`,
}

// undoStrandedRecoveries is what migration 85 added, taken back with its record.
var undoStrandedRecoveries = []string{
	`DROP INDEX job_history_stranded_idx`,
	`DROP TABLE stranded_tiers`,
	`DROP TABLE stranded_recoveries`,
	`DELETE FROM schema_migrations WHERE version = 85`,
}

// undoJobStranded is what migration 84 added, taken back with its record: the index
// first, since it names the columns.
var undoJobStranded = []string{
	`DROP INDEX job_history_launch_miss_idx`,
	`ALTER TABLE job_history DROP COLUMN stranded_at`,
	`ALTER TABLE job_history DROP COLUMN stranded`,
	`DELETE FROM schema_migrations WHERE version = 84`,
}

// undoJobDestinationOpenings is what migration 83 added, taken back with its record.
var undoJobDestinationOpenings = []string{
	`DROP TABLE job_destination_openings`,
	`DELETE FROM schema_migrations WHERE version = 83`,
}

// undoNodeCacheStores is what migration 82 added, taken back with its record.
var undoNodeCacheStores = []string{
	`DROP TABLE node_cache_stores`,
	`DELETE FROM schema_migrations WHERE version = 82`,
}

// undoJobHistoryNode is what migration 81 added, taken back with its record.
var undoJobHistoryNode = []string{
	`DROP INDEX job_history_node_finished_idx`,
	`DELETE FROM schema_migrations WHERE version = 81`,
}

// undoPoolClearance is what migration 80 added, taken back with its record.
var undoPoolClearance = []string{
	`ALTER TABLE pool_orders DROP COLUMN clear_generation`,
	`ALTER TABLE pool_orders DROP COLUMN clear_observed_at`,
	`ALTER TABLE pool_orders DROP COLUMN clear_since`,
	`ALTER TABLE pool_orders DROP COLUMN clear_dispatch`,
	`ALTER TABLE pool_orders DROP COLUMN clear_epoch`,
	`DELETE FROM schema_migrations WHERE version = 80`,
}

// rewindNewest takes the newest migration back off a migrated ledger, so the
// next migration has exactly one version to apply.
//
// IT KNOWS THAT MIGRATION'S STATEMENTS, the way the version tests beside it do:
// the table and columns migration 93 added, and its record. It refuses
// to run once a newer one exists, so the ledger it leaves is always the schema
// just before this binary's newest and, when a move is reported, its endpoints
// are {newest-1, newest}; rewinding 61 under a 62 would leave a ledger at 62 with
// 61 missing, which migrate would fill and report as {62, 61}.
func rewindNewest(t *testing.T, db *DB) {
	t.Helper()

	if latest := LatestSchemaVersion(); latest != newestMigration {
		t.Fatalf("this binary's newest migration is %d; rewindNewest takes back %d and must be "+
			"taught the newest one's statements", latest, newestMigration)
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, stmt := range undoBrowserKeepAlive {
			if _, err := tx.ExecContext(t.Context(), stmt); err != nil {
				return fmt.Errorf("%s: %w", stmt, err)
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("rewind to version %d: %v", newestMigration-1, err)
	}
}

// ledgerAt78 is a SQLite ledger migrated and then taken back to version 78, so the next
// open applies migration 79 and every one after it.
func ledgerAt78(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()

	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	rewindNewest(t, db)

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, stmt := range append(slices.Concat(undoScheduleRunAgentRestarts, undoWorkspaceHomePersistRefusal, undoApplicationEvents, undoNodeOwnAddress, undoGoldenComponents, undoWorkspaceSchedules, undoWorkspaceShares, undoApplicationEmbedOrigins, undoGoldenApplication, undoGoldenNetwork, undoWorkspaceHomeUnsettled, undoWorkspaceComputeHomes, undoNodeUpgradeClaims, undoEFSHomeProbes, undoWorkspaceConversation, undoKeptAssignments, undoWorkspaceForks, undoWorkspaceClone, undoBrowserLiveViews, undoEFSHomes, undoWorkspaceRemovalGuard, undoBrowserContexts, undoBrowserSessions, undoWorkspaceSecretsRefusal, undoWorkspaceSecretSources, undoApplications, undoWorkspaceTokenRefusal, undoWorkspaceDestroyProofs, undoWorkspaceSecrets, undoWorkspaceSuspends, undoEdgeGitHubLinks, undoEdgeTokens, undoWorkspaceNetwork, undoSealing, undoNodeMemoryGuard, undoWorkspaceOwnerIDs, undoEdgeSessions, undoWorkspaces, undoStrandedRecoveries, undoJobStranded, undoJobDestinationOpenings, undoNodeCacheStores, undoJobHistoryNode, undoPoolClearance),
			`ALTER TABLE pool_orders DROP COLUMN release_contradicted`,
			`ALTER TABLE pool_orders DROP COLUMN release_reason`,
			`ALTER TABLE pool_orders DROP COLUMN release_requested_at`,
			`DELETE FROM schema_migrations WHERE version = 79`,
		) {
			if _, err := tx.ExecContext(t.Context(), stmt); err != nil {
				return fmt.Errorf("%s: %w", stmt, err)
			}
		}

		// THE FIXTURE IS AT 78, or it stands for a ledger that never existed: a
		// migration left unrewound would be skipped by the open under test.
		var newest int
		if err := tx.QueryRowContext(t.Context(), `SELECT MAX(version) FROM schema_migrations`).Scan(&newest); err != nil {
			return err
		}
		if newest != 78 {
			return fmt.Errorf("the rewound ledger's newest migration is %d, not 78", newest)
		}

		return nil
	}); err != nil {
		t.Fatalf("rewind to version 78: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("close the rewound ledger: %v", err)
	}

	return dir
}

// AN OPEN THROUGH A VERSION STOPS THERE, and the next open applies what is left
// and says so (#1130). The ledger it leaves records exactly the versions up to
// the bound, so a later open's report is {bound, newest}.
//
// SEVERAL BOUNDS, so an option that answered every bound with the newest but one
// would fail, and the first move compared whole, so one reported as not known to
// have committed would fail too.
func TestAnOpenThroughAVersionStopsThere(t *testing.T) {
	t.Parallel()

	latest := LatestSchemaVersion()

	for _, bound := range []int{1, latest / 2, latest - 1} {
		t.Run(fmt.Sprint(bound), func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			db, err := Open(t.Context(), dir, WithSchemaThrough(bound))
			if err != nil {
				t.Fatalf("Open through version %d: %v", bound, err)
			}

			applied, err := readAppliedMigrations(t.Context(), ReadQueries(db.Reader()))
			if err != nil {
				t.Fatalf("read schema_migrations: %v", err)
			}

			if moved, ok := errors.AsType[*SchemaMoved](db.UnclaimedMove()); !ok ||
				*moved != (SchemaMoved{From: 0, To: bound}) {
				t.Errorf("the open through %d reports %v, want {0, %d}", bound, db.UnclaimedMove(), bound)
			}

			if err := db.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}

			if len(applied) != bound {
				t.Errorf("the open through %d recorded %d migrations", bound, len(applied))
			}

			for v := 1; v <= bound; v++ {
				if _, ok := applied[v]; !ok {
					t.Errorf("migration %d is not recorded", v)
				}
			}

			again, err := Open(t.Context(), dir)
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}

			t.Cleanup(func() { _ = again.Close() })

			if moved, ok := errors.AsType[*SchemaMoved](again.UnclaimedMove()); !ok ||
				*moved != (SchemaMoved{From: bound, To: latest}) {
				t.Errorf("the open after one through %d reports %v, want {%d, %d}", bound,
					again.UnclaimedMove(), bound, latest)
			}
		})
	}
}

// AND A BOUNDED OPEN STILL VERIFIES WHAT IT FINDS: a ledger past the bound whose
// newest migration was recorded with other SQL is refused, as an open without
// the bound refuses it, and so is one where an unrecorded version lies between
// the bound and that record, which a bounded open that stopped at the first
// version past the bound would never reach. And not only the newest record, and
// not only a checksum's shape: an earlier record past a gap carrying the newest
// one's valid checksum is refused by name.
func TestAnOpenThroughAVersionVerifiesWhatIsPastIt(t *testing.T) {
	t.Parallel()

	latest := LatestSchemaVersion()

	for name, c := range map[string]struct {
		bound   int
		dropped []int
		// edited is the version recorded with other SQL, and copied the version
		// whose own, valid checksum it is given, or zero for a made-up one.
		edited, copied int
	}{
		"contiguous": {bound: latest - 1, edited: latest},
		"past a gap": {bound: latest - 2, dropped: []int{latest - 1}, edited: latest},
		"an earlier record past a gap, with another's checksum": {
			bound: latest - 3, dropped: []int{latest - 2}, edited: latest - 1, copied: latest,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			db, err := Open(t.Context(), dir)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}

			if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
				for _, v := range c.dropped {
					if _, err := tx.ExecContext(t.Context(), `DELETE FROM schema_migrations WHERE version = ?`,
						v); err != nil {
						return err
					}
				}

				return nil
			}); err != nil {
				t.Fatalf("drop the gap's records: %v", err)
			}

			if err := db.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}

			// FIRST WITH THE RECORD AS IT WAS WRITTEN, so a bounded open that
			// refused every record past its bound would fail here: it is
			// accepted, nothing moves, and the gap stays a gap.
			intact, err := Open(t.Context(), dir, WithSchemaThrough(c.bound))
			if err != nil {
				t.Fatalf("an open through %d refused a ledger whose records are as written: %v", c.bound, err)
			}

			applied, err := readAppliedMigrations(t.Context(), ReadQueries(intact.Reader()))
			if err != nil {
				t.Fatalf("read schema_migrations: %v", err)
			}

			if moved := intact.UnclaimedMove(); moved != nil {
				t.Errorf("an open through %d over a ledger past it reports %v, want no move", c.bound, moved)
			}

			for v := c.edited; v <= latest; v++ {
				if _, ok := applied[v]; !ok {
					t.Errorf("migration %d's record is gone after an open through %d", v, c.bound)
				}
			}

			for _, v := range c.dropped {
				if _, ok := applied[v]; ok {
					t.Errorf("an open through %d applied migration %d, past its bound", c.bound, v)
				}
			}

			checksum := "edited"
			if c.copied != 0 {
				checksum = applied[c.copied].checksum
			}

			if err := intact.Tx(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(),
					`UPDATE schema_migrations SET checksum = ? WHERE version = ?`, checksum, c.edited)

				return err
			}); err != nil {
				t.Fatalf("record migration %d with other SQL: %v", c.edited, err)
			}

			if err := intact.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}

			bounded, err := Open(t.Context(), dir, WithSchemaThrough(c.bound))
			if err == nil {
				_ = bounded.Close()

				t.Fatalf("an open through %d accepted a ledger whose migration %d was recorded with "+
					"other SQL", c.bound, c.edited)
			}

			if !strings.Contains(err.Error(), fmt.Sprintf("migration %d ", c.edited)) ||
				!strings.Contains(err.Error(), "applied with different SQL") {
				t.Fatalf("the bounded open's refusal = %v, want migration %d's checksum", err, c.edited)
			}
		})
	}
}

// rewoundLedger is a SQLite ledger in a fresh directory, migrated and then one
// version behind this binary.
func rewoundLedger(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()

	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	rewindNewest(t, db)

	if err := db.Close(); err != nil {
		t.Fatalf("close the rewound ledger: %v", err)
	}

	return dir
}

// A MIGRATION SAYS WHAT IT MOVED, AND ONLY WHAT IT MOVED. The report is what a
// caller joins to a failure after it, so a move that went unreported is a
// process that gives up claiming it changed nothing, and a move reported when
// nothing was applied sends an operator after a schema change that never
// happened.
func TestAMigrationReportsWhatItMoved(t *testing.T) {
	t.Parallel()

	dir := rewoundLedger(t)

	// A bare handle over the rewound file, so the migration this test asks for is
	// the first one anything runs against it.
	pools, err := newSQLiteBackend(dir).dataSources()
	if err != nil {
		t.Fatalf("dataSources: %v", err)
	}

	w, err := sql.Open("sqlite", pools.writer)
	if err != nil {
		t.Fatalf("open the writer: %v", err)
	}

	t.Cleanup(func() { _ = w.Close() })

	db := &DB{w: w, backend: newSQLiteBackend(dir)}

	moved, err := db.migrate(t.Context(), openMode{})
	if err != nil {
		t.Fatalf("migrate the rewound ledger: %v", err)
	}

	want := SchemaMoved{From: newestMigration - 1, To: newestMigration}
	if moved == nil || *moved != want {
		t.Fatalf("migrating a ledger one version behind reported %+v, want %+v", moved, want)
	}

	if moved, err := db.migrate(t.Context(), openMode{}); err != nil || moved != nil {
		t.Errorf("migrating a current ledger reported (%+v, %v), want nothing moved", moved, err)
	}
}

// AN OPEN REFUSED AFTER ITS MIGRATION SAYS WHAT IT LEFT BEHIND. The watermark is
// read after the migration, because its table arrived in one, so a binary newer
// in schema and older in release migrates the ledger and is then refused by it:
// the refusal alone would read as "nothing happened" to a ledger that moved.
func TestAnOpenRefusedAfterItsMigrationSaysWhatItMoved(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	serveAs(t, dir, "v0.5.0")

	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	rewindNewest(t, db)

	if err := db.Close(); err != nil {
		t.Fatalf("close the rewound ledger: %v", err)
	}

	_, err = Open(t.Context(), dir, WithRunningRelease("v0.4.9"))
	if !errors.Is(err, ErrReleaseBehind) {
		t.Fatalf("an older release opened a ledger a newer one served: %v", err)
	}

	moved, ok := errors.AsType[*SchemaMoved](err)
	if !ok || moved.From != newestMigration-1 || moved.To != newestMigration || moved.Unknown {
		t.Fatalf("the refusal after a migration does not carry what it moved: %v", err)
	}

	for _, want := range []string{
		fmt.Sprintf("from schema %d to schema %d", newestMigration-1, newestMigration),
		"do not move back",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}

	// AND A REFUSAL WITH NOTHING MIGRATED SAYS NOTHING MOVED.
	_, err = Open(t.Context(), dir, WithRunningRelease("v0.4.9"))
	if !errors.Is(err, ErrReleaseBehind) {
		t.Fatalf("the second refused open: %v", err)
	}

	if moved, ok := errors.AsType[*SchemaMoved](err); ok {
		t.Errorf("a refused open that migrated nothing reported %+v", moved)
	}
}

// errReplyLost is a COMMIT the database carried out and never confirmed.
var errReplyLost = errors.New("state test: the connection closed before the COMMIT was answered")

// A COMMIT NOBODY ANSWERED IS COULD-NOT-TELL, NEVER "NOTHING MOVED". The driver
// below commits for real and then reports a failure, which is what a reply lost
// on the way back looks like from here; the ledger did move, and a report that
// said otherwise would be read as permission to run the older binary.
func TestAMigrationWhoseCommitWasNotAnsweredIsReportedAsUnknown(t *testing.T) {
	t.Parallel()

	dir := rewoundLedger(t)

	pools, err := newSQLiteBackend(dir).dataSources()
	if err != nil {
		t.Fatalf("dataSources: %v", err)
	}

	probe, err := sql.Open("sqlite", pools.writer)
	if err != nil {
		t.Fatalf("open the driver: %v", err)
	}

	drv := probe.Driver()

	if err := probe.Close(); err != nil {
		t.Fatalf("close the probe: %v", err)
	}

	w := sql.OpenDB(lostReplyConnector{drv: drv, dsn: pools.writer})

	t.Cleanup(func() { _ = w.Close() })

	db := &DB{w: w, backend: newSQLiteBackend(dir)}

	moved, err := db.migrate(t.Context(), openMode{})
	if !errors.Is(err, errReplyLost) {
		t.Fatalf("a commit whose reply was lost reported %v", err)
	}

	want := SchemaMoved{From: newestMigration - 1, To: newestMigration, Unknown: true}
	if moved == nil || *moved != want {
		t.Fatalf("a commit whose reply was lost reported the move as %+v, want %+v", moved, want)
	}

	if !strings.Contains(moved.Error(), "could not tell") {
		t.Errorf("an unknown move does not say it could not tell: %v", moved)
	}

	// THE LEDGER DID MOVE, which is why Unknown can never be read as "no". Read
	// through a bare connection: any open would migrate it first.
	if got := appliedVersion(t, dir); got != newestMigration {
		t.Errorf("the ledger whose commit went unanswered is at version %d, want %d", got, newestMigration)
	}
}

// appliedVersion is the newest migration a SQLite ledger records, read through
// a bare connection so the read cannot migrate it.
func appliedVersion(t *testing.T, dir string) int {
	t.Helper()

	pools, err := newSQLiteBackend(dir).dataSources()
	if err != nil {
		t.Fatalf("dataSources: %v", err)
	}

	r, err := sql.Open("sqlite", pools.reader)
	if err != nil {
		t.Fatalf("open a bare reader: %v", err)
	}

	defer func() { _ = r.Close() }()

	var version int
	if err := r.QueryRowContext(t.Context(),
		`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatalf("read the applied version: %v", err)
	}

	return version
}

// A STOP BEFORE THE COMMIT MOVED NOTHING, AND SAYS SO. The driver below cancels
// the migration's context as the last migration is recorded, so the statements
// ran and the COMMIT was never sent: database/sql answers an ended context
// without sending one. Reporting that as could-not-tell would turn every stop
// during a migration into a failure for a ledger that is exactly as it was.
func TestAMigrationStoppedBeforeItsCommitMovedNothing(t *testing.T) {
	t.Parallel()

	dir := rewoundLedger(t)

	pools, err := newSQLiteBackend(dir).dataSources()
	if err != nil {
		t.Fatalf("dataSources: %v", err)
	}

	probe, err := sql.Open("sqlite", pools.writer)
	if err != nil {
		t.Fatalf("open the driver: %v", err)
	}

	drv := probe.Driver()

	if err := probe.Close(); err != nil {
		t.Fatalf("close the probe: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	w := sql.OpenDB(stopAtRecordConnector{drv: drv, dsn: pools.writer, cancel: cancel})

	t.Cleanup(func() { _ = w.Close() })

	db := &DB{w: w, backend: newSQLiteBackend(dir)}

	moved, err := db.migrate(ctx, openMode{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a migration stopped before its commit reported %v", err)
	}

	if moved != nil {
		t.Errorf("a migration stopped before its commit reported %+v", moved)
	}

	if got := appliedVersion(t, dir); got != newestMigration-1 {
		t.Errorf("a migration stopped before its commit left the ledger at %d, want %d",
			got, newestMigration-1)
	}
}

// stopAtRecordConnector hands out real SQLite connections that cancel the
// caller's context once a migration has been recorded, inside the transaction.
type stopAtRecordConnector struct {
	drv    driver.Driver
	dsn    string
	cancel context.CancelFunc
}

func (c stopAtRecordConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}

	return stopAtRecordConn{Conn: conn, cancel: c.cancel}, nil
}

func (c stopAtRecordConnector) Driver() driver.Driver { return c.drv }

type stopAtRecordConn struct {
	driver.Conn

	cancel context.CancelFunc
}

func (c stopAtRecordConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	begin, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("state test: the SQLite connection has no BeginTx")
	}

	return begin.BeginTx(ctx, opts)
}

func (c stopAtRecordConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.Conn.Prepare(query)
	if err != nil || !strings.Contains(query, "INSERT INTO schema_migrations") {
		return stmt, err
	}

	return stopAtRecordStmt{Stmt: stmt, cancel: c.cancel}, nil
}

type stopAtRecordStmt struct {
	driver.Stmt

	cancel context.CancelFunc
}

func (s stopAtRecordStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	exec, ok := s.Stmt.(driver.StmtExecContext)
	if !ok {
		return nil, errors.New("state test: the SQLite statement has no ExecContext")
	}

	res, err := exec.ExecContext(ctx, args)

	s.cancel()

	return res, err
}

// AN OPEN THAT MIGRATED AND WAS STOPPED BEFORE ITS CLAIM SAYS WHAT IT MOVED, and
// a claim that succeeded makes the move the deployment's. The claim is what
// records this release, so until it lands an older billet is refused by the
// schema alone, and a stop there that read as clean would hide that.
func TestAnOpenStoppedBeforeItsClaimSaysWhatItMoved(t *testing.T) {
	t.Parallel()

	db, err := Open(t.Context(), rewoundLedger(t), WithRunningRelease("v0.5.0"))
	if err != nil {
		t.Fatalf("Open the rewound ledger: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	stopped, stop := context.WithCancel(t.Context())
	stop()

	_, err = db.ClaimController(stopped, "controller", "deployment-a")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a claim on a stopped context returned %v", err)
	}

	moved, ok := errors.AsType[*SchemaMoved](err)
	if !ok || moved.From != newestMigration-1 || moved.To != newestMigration {
		t.Fatalf("a claim stopped after its open migrated does not say what moved: %v", err)
	}

	if StoppedBy(stopped, err) {
		t.Error("a claim stopped after its open moved the schema reads as a clean stop")
	}

	// THE CLAIM THAT LANDS MAKES THE MOVE THE DEPLOYMENT'S, so a later failure is
	// not reported as one.
	if _, err := db.ClaimController(t.Context(), "controller", "deployment-a"); err != nil {
		t.Fatalf("ClaimController: %v", err)
	}

	_, err = db.ClaimController(stopped, "controller", "deployment-a")
	if moved, ok := errors.AsType[*SchemaMoved](err); ok || !StoppedBy(stopped, err) {
		t.Errorf("a claim stopped after a claim recorded the release reported %v (move %+v)", err, moved)
	}
}

// bareStandby is a standby handle over dir's ledger, its writes through w: the
// shape of a promoting PostgreSQL standby on the one engine a unit test needs no
// server for. The SQLite backend's claim answers from a lock the handle is
// taken to hold, so the promotion's migration and its claim are what run.
func bareStandby(t *testing.T, dir string, w *sql.DB) *DB {
	t.Helper()

	t.Cleanup(func() { _ = w.Close() })

	db := &DB{w: w, backend: newSQLiteBackend(dir)}
	db.standby.Store(true)
	db.revalidate.Store(true)

	return db
}

// sqliteWriter is a plain writer pool over dir's ledger.
func sqliteWriter(t *testing.T, dir string) *sql.DB {
	t.Helper()

	pools, err := newSQLiteBackend(dir).dataSources()
	if err != nil {
		t.Fatalf("dataSources: %v", err)
	}

	w, err := sql.Open("sqlite", pools.writer)
	if err != nil {
		t.Fatalf("open the writer: %v", err)
	}

	return w
}

// A PROMOTION WHOSE COMMIT NOBODY ANSWERED SAYS SO IN ITS REFUSAL, not only in
// what migrate returned: the claim is where a control plane hears about it.
func TestAPromotionWhoseMigrationWentUnansweredSaysItCouldNotTell(t *testing.T) {
	t.Parallel()

	dir := rewoundLedger(t)

	pools, err := newSQLiteBackend(dir).dataSources()
	if err != nil {
		t.Fatalf("dataSources: %v", err)
	}

	probe := sqliteWriter(t, dir)
	drv := probe.Driver()

	if err := probe.Close(); err != nil {
		t.Fatalf("close the probe: %v", err)
	}

	standby := bareStandby(t, dir, sql.OpenDB(lostReplyConnector{drv: drv, dsn: pools.writer}))

	_, err = standby.ClaimController(t.Context(), "standby", "deployment-a")

	moved, ok := errors.AsType[*SchemaMoved](err)
	if !ok || !moved.Unknown || moved.From != newestMigration-1 || moved.To != newestMigration {
		t.Fatalf("a promotion whose migration went unanswered refused with %v", err)
	}

	if !standby.standby.Load() {
		t.Error("a refused promotion left the standby latch off")
	}
}

// A RETRY STOPPED IN ITS OWN MIGRATION STILL SAYS WHAT AN EARLIER ONE MOVED. The
// retry has nothing left to apply, so its own migration moves nothing and is
// stopped at its BEGIN; what the handle carries from the attempt before is all
// that says the ledger moved, and without it the stop reads as a clean one.
func TestARetryStoppedInItsMigrationSaysWhatAnEarlierAttemptMoved(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	standby := bareStandby(t, dir, sqliteWriter(t, dir))

	// WHAT THE EARLIER ATTEMPT LEFT, as TestAPromotionRefusedAfterItsMigrationSaysWhatItMoved
	// produces it against a real server.
	standby.unclaimedMove = &SchemaMoved{From: newestMigration - 1, To: newestMigration}

	stopped, stop := context.WithCancel(t.Context())
	stop()

	_, err = standby.ClaimController(stopped, "standby", "deployment-a")
	if !strings.Contains(fmt.Sprint(err), "migrate on promotion") {
		t.Fatalf("the retry was meant to be stopped in its migration and returned %v", err)
	}

	if moved, ok := errors.AsType[*SchemaMoved](err); !ok || StoppedBy(stopped, err) {
		t.Errorf("a retry stopped in its migration forgot what the earlier attempt moved (%+v): %v", moved, err)
	}
}

// lostReplyConnector hands out real SQLite connections whose COMMIT succeeds
// and then reports errReplyLost.
type lostReplyConnector struct {
	drv driver.Driver
	dsn string
}

func (c lostReplyConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}

	return lostReplyConn{Conn: conn}, nil
}

func (c lostReplyConnector) Driver() driver.Driver { return c.drv }

type lostReplyConn struct{ driver.Conn }

func (c lostReplyConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	begin, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("state test: the SQLite connection has no BeginTx")
	}

	tx, err := begin.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}

	return lostReplyTx{Tx: tx}, nil
}

type lostReplyTx struct{ driver.Tx }

func (t lostReplyTx) Commit() error {
	if err := t.Tx.Commit(); err != nil {
		return err
	}

	return errReplyLost
}

// A PROMOTION REFUSED AFTER ITS MIGRATION SAYS WHAT IT MOVED (#148). The
// migration commits on its own before the claim's transaction, so a standby
// refused there gives back the exclusion and the latch and leaves the ledger on
// the newer schema; the refusal has to say so, and the latch and the exclusion
// still have to come back.
func TestAPromotionRefusedAfterItsMigrationSaysWhatItMoved(t *testing.T) {
	dsn := requirePostgres(t)

	leader, err := OpenPostgres(t.Context(), t.TempDir(), dsn)
	if err != nil {
		t.Fatalf("OpenPostgres: %v", err)
	}

	if _, err := leader.ClaimController(t.Context(), "leader", testDeployment); err != nil {
		t.Fatalf("the leader could not claim: %v", err)
	}

	// THE LEADER IS AN OLDER BINARY, one migration behind the standby: the
	// follower-first shape, where the promotion is what migrates.
	rewindNewest(t, leader)

	if err := leader.Close(); err != nil {
		t.Fatalf("closing the leader: %v", err)
	}

	standby := openStandby(t, dsn)

	_, err = standby.ClaimController(t.Context(), "standby", "a-different-deployment")
	if !errors.Is(err, ErrForeignLedger) {
		t.Fatalf("expected ErrForeignLedger past the migration; got %v", err)
	}

	moved, ok := errors.AsType[*SchemaMoved](err)
	if !ok || moved.From != newestMigration-1 || moved.To != newestMigration || moved.Unknown {
		t.Fatalf("a promotion refused after migrating does not say what it moved: %v", err)
	}

	if err := standby.Tx(t.Context(), func(*sql.Tx) error {
		t.Error("the callback must not run for a standby whose claim did not complete")

		return nil
	}); !errors.Is(err, ErrStandby) {
		t.Fatalf("a standby refused after migrating could write; got %v", err)
	}

	// AND ITS READS RE-CHECK THE SCHEMA AGAIN, because with the exclusion given
	// back another controller can migrate under it.
	if !standby.revalidate.Load() {
		t.Error("a refused promotion left the standby's reads without their schema re-check")
	}

	// THE MOVE STAYS THIS HANDLE'S UNTIL A CLAIM LANDS: a later attempt stopped
	// before it does still says what moved.
	stopped, stop := context.WithCancel(t.Context())
	stop()

	_, err = standby.ClaimController(stopped, "standby", testDeployment)
	if moved, ok := errors.AsType[*SchemaMoved](err); !ok || StoppedBy(stopped, err) {
		t.Errorf("a stopped retry after a refused promotion forgot what it moved (%+v): %v", moved, err)
	}

	plane, err := OpenPostgres(t.Context(), t.TempDir(), dsn)
	if err != nil {
		t.Fatalf("a controller could not start after a refused promotion released nothing: %v", err)
	}

	t.Cleanup(func() { _ = plane.Close() })

	// AND SO DOES A WAIT STOPPED BEHIND THE CONTROLLER THAT TOOK OVER.
	waiting, stopWaiting := context.WithCancel(t.Context())
	defer stopWaiting()

	_, err = standby.AwaitController(waiting, "standby", testDeployment,
		func(ControllerClaim) { stopWaiting() })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a stopped wait returned %v", err)
	}

	if moved, ok := errors.AsType[*SchemaMoved](err); !ok || StoppedBy(waiting, err) {
		t.Errorf("a wait stopped after a refused promotion forgot what it moved (%+v): %v", moved, err)
	}
}

// THE STOP IS THE CONTEXT'S OWN REASON AND NOTHING ELSE. Each case is a way a
// control plane's startup has ended, and the answer is the exit status it earns.
func TestStoppedByIsTheContextsOwnReasonAndNothingElse(t *testing.T) {
	t.Parallel()

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	expired, expire := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer expire()

	stop := fmt.Errorf("server: reclaim abandoned capacity: begin write tx: %w", context.Canceled)
	fault := errors.New("close the claim's connection: broken pipe")

	for _, c := range []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"the stop", cancelled, stop, true},
		{"a stop with a cleanup that succeeded", cancelled, errors.Join(stop, nil), true},
		{"nothing failed", cancelled, nil, false},
		{"a live process's inner cancellation", t.Context(), stop, false},
		{"a fault joined to the stop", cancelled, errors.Join(stop, fault), false},
		{"a schema moved before the stop", cancelled, errors.Join(stop, &SchemaMoved{From: 59, To: 60}), false},
		{"an inner budget under a stop", cancelled, fmt.Errorf("migrate: %w", context.DeadlineExceeded), false},
		{"the caller's own deadline", expired, fmt.Errorf("listener: %w", context.DeadlineExceeded), true},
		{"a cancellation under the caller's deadline", expired, stop, false},
	} {
		if got := StoppedBy(c.ctx, c.err); got != c.want {
			t.Errorf("%s: StoppedBy = %v, want %v (err %v)", c.name, got, c.want, c.err)
		}
	}
}

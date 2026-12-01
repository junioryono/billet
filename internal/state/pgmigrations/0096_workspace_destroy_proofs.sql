-- migration 96: workspace_destroy_proofs
--
-- The twin of internal/state/migrations/0096_workspace_destroy_proofs.sql; the reasoning is there.
-- +billet:statement
CREATE TABLE workspace_dispatches (
    workspace_id text PRIMARY KEY NOT NULL,
    first_at text NOT NULL,
    store_checked bigint NOT NULL DEFAULT 0 CHECK (store_checked IN (0, 1))
);
-- +billet:end

-- +billet:statement
INSERT INTO workspace_dispatches (workspace_id, first_at) SELECT id, created_at FROM workspaces;
-- +billet:end

-- +billet:statement
CREATE TABLE lost_workspace_stores (
    id text PRIMARY KEY NOT NULL,
    store_id text NOT NULL,
    reason text NOT NULL,
    acknowledged_by text NOT NULL,
    acknowledged_at text NOT NULL,
    ended_at text NOT NULL DEFAULT '',
    ended_by text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX lost_workspace_stores_open_idx ON lost_workspace_stores(store_id) WHERE ended_at = '';
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_destroy_proofs (
    workspace_id text PRIMARY KEY NOT NULL,
    proof text NOT NULL,
    lost_store text NOT NULL DEFAULT '',
    recorded_at text NOT NULL
);
-- +billet:end

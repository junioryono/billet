-- migration 102: browser contexts
--
-- The twin of internal/state/migrations/0102_browser_contexts.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE browser_contexts (
    id text PRIMARY KEY NOT NULL,
    application_id text NOT NULL,
    external_id text NOT NULL,
    chosen text NOT NULL,
    pinned text NOT NULL DEFAULT '',
    pinned_golden_id text NOT NULL DEFAULT '',
    pinned_chrome text NOT NULL DEFAULT '',
    egress_pool text NOT NULL DEFAULT '',
    stealth bigint NOT NULL DEFAULT 0 CHECK (stealth IN (0, 1)),
    ready_version text NOT NULL DEFAULT '',
    epoch bigint NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    created_at text NOT NULL,
    created_by text NOT NULL DEFAULT '',
    deleted_at text NOT NULL DEFAULT '',
    deleted_by text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX browser_contexts_external_idx ON browser_contexts(application_id, external_id)
    WHERE deleted_at = '';
-- +billet:end

-- +billet:statement
CREATE INDEX browser_contexts_deleted_idx ON browser_contexts(deleted_at)
    WHERE deleted_at <> '';
-- +billet:end

-- +billet:statement
CREATE TABLE browser_context_versions (
    id text PRIMARY KEY NOT NULL,
    context_id text NOT NULL,
    session_id text NOT NULL,
    state text NOT NULL,
    golden_id text NOT NULL,
    chrome text NOT NULL DEFAULT '',
    identity text NOT NULL DEFAULT '',
    object_key text NOT NULL,
    store text NOT NULL,
    data_key_id text NOT NULL,
    plain_size bigint NOT NULL DEFAULT 0 CHECK (plain_size >= 0),
    plain_digest text NOT NULL DEFAULT '',
    sealed_size bigint NOT NULL DEFAULT 0 CHECK (sealed_size >= 0),
    reason text NOT NULL DEFAULT '',
    save_by text NOT NULL,
    created_at text NOT NULL,
    settled_at text NOT NULL DEFAULT '',
    blob_gone_at text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX browser_context_versions_session_idx ON browser_context_versions(session_id);
-- +billet:end

-- +billet:statement
CREATE INDEX browser_context_versions_context_idx ON browser_context_versions(context_id, created_at);
-- +billet:end

-- +billet:statement
CREATE INDEX browser_context_versions_blob_idx ON browser_context_versions(state)
    WHERE blob_gone_at = '';
-- +billet:end

-- +billet:statement
ALTER TABLE browser_sessions ADD COLUMN persist bigint NOT NULL DEFAULT 0 CHECK (persist IN (0, 1));
-- +billet:end

-- +billet:statement
ALTER TABLE browser_sessions ADD COLUMN from_version text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
CREATE INDEX browser_sessions_context_idx ON browser_sessions(context_id)
    WHERE context_id <> '' AND state NOT IN ('released', 'failed');
-- +billet:end

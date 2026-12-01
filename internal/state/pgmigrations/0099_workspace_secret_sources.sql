-- migration 99: workspace_secret_sources
--
-- The twin of internal/state/migrations/0099_workspace_secret_sources.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE workspace_secret_sources (
    id text PRIMARY KEY NOT NULL,
    scope_kind text NOT NULL,
    scope_id text NOT NULL,
    kind text NOT NULL,
    name text NOT NULL,
    data_key_id text NOT NULL,
    sealed_token text NOT NULL,
    token_version bigint NOT NULL CHECK (token_version >= 1),
    revision bigint NOT NULL DEFAULT 0 CHECK (revision >= 0),
    sync_state text NOT NULL,
    sync_reason text NOT NULL DEFAULT '',
    synced_at text NOT NULL DEFAULT '',
    created_by text NOT NULL,
    created_at text NOT NULL,
    removed_by text NOT NULL DEFAULT '',
    removed_at text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_secret_sources_name_idx ON workspace_secret_sources(scope_kind, scope_id, name)
    WHERE removed_at = '';
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_secrets_source_idx ON workspace_secrets(source_id)
    WHERE removed_at = '';
-- +billet:end

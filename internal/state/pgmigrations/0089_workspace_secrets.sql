-- migration 89: workspace_secrets
--
-- The twin of internal/state/migrations/0089_workspace_secrets.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE secret_keys (
    id text PRIMARY KEY NOT NULL,
    fingerprint text NOT NULL,
    state text NOT NULL,
    created_by text NOT NULL DEFAULT '',
    created_at text NOT NULL,
    retired_at text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX secret_keys_current_idx ON secret_keys(state)
    WHERE state = 'current';
-- +billet:end

-- +billet:statement
CREATE TABLE secret_data_keys (
    id text PRIMARY KEY NOT NULL,
    scope_kind text NOT NULL,
    scope_id text NOT NULL,
    key_id text NOT NULL,
    wrapped text NOT NULL,
    created_at text NOT NULL,
    rewrapped_at text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX secret_data_keys_scope_idx ON secret_data_keys(scope_kind, scope_id);
-- +billet:end

-- +billet:statement
CREATE INDEX secret_data_keys_key_idx ON secret_data_keys(key_id);
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_secrets (
    id text PRIMARY KEY NOT NULL,
    scope_kind text NOT NULL,
    scope_id text NOT NULL,
    scope_name text NOT NULL DEFAULT '',
    target_kind text NOT NULL,
    name text NOT NULL,
    confirmed bigint NOT NULL DEFAULT 0 CHECK (confirmed IN (0, 1)),
    source text NOT NULL,
    source_id text NOT NULL DEFAULT '',
    reference text NOT NULL DEFAULT '',
    repository_policy text NOT NULL,
    version bigint NOT NULL DEFAULT 0 CHECK (version >= 0),
    data_key_id text NOT NULL DEFAULT '',
    sealed text NOT NULL DEFAULT '',
    value_state text NOT NULL,
    stale_reason text NOT NULL DEFAULT '',
    value_at text NOT NULL DEFAULT '',
    declared_by text NOT NULL,
    declared_at text NOT NULL,
    updated_by text NOT NULL DEFAULT '',
    updated_at text NOT NULL,
    removed_by text NOT NULL DEFAULT '',
    removed_at text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_secrets_name_idx ON workspace_secrets(scope_kind, scope_id, target_kind, name)
    WHERE removed_at = '';
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_secret_repositories (
    secret_id text NOT NULL,
    repository_id bigint NOT NULL CHECK (repository_id > 0),
    repository text NOT NULL DEFAULT '',
    PRIMARY KEY (secret_id, repository_id)
);
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_secret_repositories_repository_idx ON workspace_secret_repositories(repository_id);
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_secret_events (
    id text PRIMARY KEY NOT NULL,
    at text NOT NULL,
    kind text NOT NULL,
    scope_kind text NOT NULL DEFAULT '',
    scope_id text NOT NULL DEFAULT '',
    secret_id text NOT NULL DEFAULT '',
    target_kind text NOT NULL DEFAULT '',
    name text NOT NULL DEFAULT '',
    actor text NOT NULL,
    workspace_id text NOT NULL DEFAULT '',
    compute_id text NOT NULL DEFAULT '',
    detail text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_secret_events_at_idx ON workspace_secret_events(at);
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_secret_events_scope_idx ON workspace_secret_events(scope_kind, scope_id);
-- +billet:end

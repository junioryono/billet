-- migration 95: workspace_secrets
--
-- The twin of internal/state/migrations/0095_workspace_secrets.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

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

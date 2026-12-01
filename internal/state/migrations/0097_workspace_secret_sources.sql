-- migration 97: workspace_secret_sources
--
-- WHERE A WORKSPACE SECRET'S VALUE COMES FROM WHEN BILLET DOES NOT HOLD IT (#1008,
-- ADR-043): an outside source, so far 1Password through a service account, whose
-- token billet keeps to read the values a scope's declarations reference.
--
-- A SOURCE IS BOUND TO A SCOPE: a declaration may name only a source registered at its
-- own scope, so a repository's admin cannot point a reference at a token another scope
-- registered. Its token is sealed through billet's one envelope encryption (#1024)
-- under the scope's data key in the workspace-secrets domain, as a value is, but bound
-- to the source's id and its token's version under field names no value's binding
-- uses, so a token never opens as a value nor a value as a token; and it is kept in
-- this table alone, which no statement that resolves a workspace's secrets reads, so
-- no token is ever delivered.
--
-- REVISION IS WHAT A SYNC IS RECORDED AGAINST: every change of the token, of the
-- standing declarations naming the source and of a sync's recorded outcome takes it
-- one further, so a sync, whole or failed, is recorded only over the source it read,
-- and a late one never overwrites a newer outcome. The index on workspace_secrets
-- finds a source's declarations without reading every scope's.
--
-- sync_state is never, current or stale: whether the last sync read every value it
-- references (current), could not (stale, with sync_reason, every last good value kept
-- and its declarations stale too), or none has run. A sync never removes a value or a
-- declaration on absence; a source is removed only by an explicit act, and only when
-- no standing declaration names it.
--
-- kind is closed in Go, for the reason migration 35 gives. No foreign keys, for the
-- reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE workspace_secret_sources (
    id TEXT PRIMARY KEY NOT NULL,
    scope_kind TEXT NOT NULL,
    scope_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    name TEXT NOT NULL,
    data_key_id TEXT NOT NULL,
    sealed_token TEXT NOT NULL,
    token_version INTEGER NOT NULL CHECK (token_version >= 1),
    revision INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0),
    sync_state TEXT NOT NULL,
    sync_reason TEXT NOT NULL DEFAULT '',
    synced_at TEXT NOT NULL DEFAULT '',
    created_by TEXT NOT NULL,
    created_at TEXT NOT NULL,
    removed_by TEXT NOT NULL DEFAULT '',
    removed_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_secret_sources_name_idx ON workspace_secret_sources(scope_kind, scope_id, name)
    WHERE removed_at = ''
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_secrets_source_idx ON workspace_secrets(source_id)
    WHERE removed_at = ''
-- +billet:end

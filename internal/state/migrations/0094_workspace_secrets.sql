-- migration 94: workspace_secrets
--
-- WORKSPACE SECRETS (#1008): what an owner, a repository or an organisation gives
-- its workspaces, stored sealed. The mapping is billet's: which names and paths
-- exist, at which scope and for which repositories is declared here by someone the
-- control plane proved may write that scope, and a value comes either from billet
-- itself or from an outside reference the declaration names, which supplies the value
-- and nothing else.
--
-- NO KEY IS IN THIS LEDGER. Each value is sealed through billet's one envelope
-- encryption (#1024, migration 90, ADR-039) under its scope's data key in the
-- workspace-secrets domain, whose row in sealing_data_keys data_key_id names; that
-- data key is wrapped under a key-encryption key the ledger names by id and never
-- holds. So a copy of the ledger (an archive, a replica, a dump) opens no value on its
-- own, and a shred of the scope's data key destroys every value of the scope at once.
--
-- workspace_secrets is one declaration: an environment variable or a file at a path,
-- at a scope, its value sealed (base64) and bound to its place: the domain, the
-- scope, this row's id, its target, name and version, and the data key, so a writer
-- cannot swap one row's ciphertext into another's or bring an older one back under a
-- newer version. value_state is unset (no value yet), current or stale (a sync could
-- not tell, so the last value is kept and reported). A row is removed only by an
-- explicit act, recorded with who and when, never because something it came from went
-- missing. confirmed records the scope admin's confirmation of a path a tool executes
-- on entry.
--
-- workspace_secret_repositories is an owner's secret's access list, or an
-- organisation's selected repositories, by GitHub's repository ids: what a workspace
-- on another repository never receives.
--
-- workspace_secret_events is the audit record: every declaration, value, removal and
-- access change, and every refusal, written in the same transaction as what it
-- records, with names and never a value. The keys' own events are sealing's
-- (sealing_events).
--
-- Every vocabulary (scope_kind, target_kind, source, value_state, repository_policy,
-- kind) is closed in Go rather than by a CHECK, for the reason migration 35 gives.
-- Ids are 32 hexadecimal digits drawn by the writer.
--
-- NO FOREIGN KEYS AND NO VIEW, for the reason migration 86 gives: a PostgreSQL
-- restore from an archive taken before this migration drops these tables one DROP
-- TABLE ... RESTRICT each.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE workspace_secrets (
    id TEXT PRIMARY KEY NOT NULL,
    scope_kind TEXT NOT NULL,
    scope_id TEXT NOT NULL,
    scope_name TEXT NOT NULL DEFAULT '',
    target_kind TEXT NOT NULL,
    name TEXT NOT NULL,
    confirmed INTEGER NOT NULL DEFAULT 0 CHECK (confirmed IN (0, 1)),
    source TEXT NOT NULL,
    source_id TEXT NOT NULL DEFAULT '',
    reference TEXT NOT NULL DEFAULT '',
    repository_policy TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 0 CHECK (version >= 0),
    data_key_id TEXT NOT NULL DEFAULT '',
    sealed TEXT NOT NULL DEFAULT '',
    value_state TEXT NOT NULL,
    stale_reason TEXT NOT NULL DEFAULT '',
    value_at TEXT NOT NULL DEFAULT '',
    declared_by TEXT NOT NULL,
    declared_at TEXT NOT NULL,
    updated_by TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    removed_by TEXT NOT NULL DEFAULT '',
    removed_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_secrets_name_idx ON workspace_secrets(scope_kind, scope_id, target_kind, name)
    WHERE removed_at = ''
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_secret_repositories (
    secret_id TEXT NOT NULL,
    repository_id INTEGER NOT NULL CHECK (repository_id > 0),
    repository TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (secret_id, repository_id)
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_secret_repositories_repository_idx ON workspace_secret_repositories(repository_id)
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_secret_events (
    id TEXT PRIMARY KEY NOT NULL,
    at TEXT NOT NULL,
    kind TEXT NOT NULL,
    scope_kind TEXT NOT NULL DEFAULT '',
    scope_id TEXT NOT NULL DEFAULT '',
    secret_id TEXT NOT NULL DEFAULT '',
    target_kind TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL DEFAULT '',
    actor TEXT NOT NULL,
    workspace_id TEXT NOT NULL DEFAULT '',
    compute_id TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_secret_events_at_idx ON workspace_secret_events(at)
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_secret_events_scope_idx ON workspace_secret_events(scope_kind, scope_id)
-- +billet:end

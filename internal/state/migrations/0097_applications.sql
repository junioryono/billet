-- migration 97: applications
--
-- APPLICATIONS AND THEIR KEYS (#1025, ADR-044): a program an operator registered to
-- call the control plane's API with keys of its own, never a person. An application
-- is owned by one of the deployment's served GitHub accounts, named by GitHub's
-- numeric id (owner_id) beside the login and the account's type as they were when
-- it was registered, for the reason migration 88 records: a login can be renamed
-- and taken. Its three quotas are written here and read in the transaction that
-- admits what they bound (#1022's sessions, #1023's contexts).
--
-- AN APPLICATION'S ROW IS NEVER DELETED. Removing one writes removed_at and
-- removed_by once and revokes every key of it in the same transaction, and the row
-- stays, so what still names it (a session whose compute is not yet proved gone)
-- keeps meaning something. A name is unique among the applications that stand,
-- which the partial index holds, so a name can be used again once its application
-- is removed.
--
-- ONLY HASHES OF A KEY, as edge_sessions (migration 87) and edge_tokens (migration
-- 92) keep: key_hash is the SHA-256 of the key the application holds, so a copy of
-- the ledger authorises nobody. display_prefix is the key's own first characters
-- (`bak_` and eight of its 43), which an operator lists and matches a leaked key
-- by, and which leaves 208 of its 256 bits out of reach. scopes is the key's
-- scopes, sorted and space-separated, closed in Go rather than by a CHECK, for the
-- reason migration 35 gives. expires_at is empty for a key made with no expiry.
-- last_used_at is written at most once a minute a key by the edge, so an operator
-- can tell a dead key from one in use before revoking it; it is a convenience and
-- decides nothing. A key is revoked once and stays revoked: revoked_at is written
-- once, with why and by whom. A key that ended (revoked, or expired) is forgotten
-- thirty days later, as a session is; application_events keeps what happened.
--
-- application_events is what was done to an application, written in the
-- transaction that did it: registered, removed, its quotas changed, a key made or
-- revoked, by whom. Never a key, and never a use of one: a key's use is #1029's
-- audit.
--
-- The partial index on revoked_at serves the edge's watch for keys revoked since it
-- last looked, which ends whatever requests they authorised; the one on expires_at
-- serves the retention sweep.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE applications (
    application_id TEXT PRIMARY KEY NOT NULL,
    name TEXT NOT NULL,
    owner_id INTEGER NOT NULL CHECK (owner_id > 0),
    owner_login TEXT NOT NULL,
    owner_type TEXT NOT NULL,
    max_contexts INTEGER NOT NULL CHECK (max_contexts > 0),
    max_concurrent_sessions INTEGER NOT NULL CHECK (max_concurrent_sessions > 0),
    max_sessions_per_minute INTEGER NOT NULL CHECK (max_sessions_per_minute > 0),
    created_at TEXT NOT NULL,
    created_by TEXT NOT NULL,
    removed_at TEXT NOT NULL DEFAULT '',
    removed_by TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX applications_standing_name_idx ON applications(name)
    WHERE removed_at = ''
-- +billet:end

-- +billet:statement
CREATE TABLE application_keys (
    key_id TEXT PRIMARY KEY NOT NULL,
    application_id TEXT NOT NULL,
    key_hash TEXT NOT NULL UNIQUE,
    display_prefix TEXT NOT NULL,
    label TEXT NOT NULL DEFAULT '',
    scopes TEXT NOT NULL,
    created_at TEXT NOT NULL,
    created_by TEXT NOT NULL,
    expires_at TEXT NOT NULL DEFAULT '',
    last_used_at TEXT NOT NULL DEFAULT '',
    revoked_at TEXT NOT NULL DEFAULT '',
    revoked_reason TEXT NOT NULL DEFAULT '',
    revoked_by TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX application_keys_application_idx ON application_keys(application_id)
-- +billet:end

-- +billet:statement
CREATE INDEX application_keys_revoked_idx ON application_keys(revoked_at)
    WHERE revoked_at <> ''
-- +billet:end

-- +billet:statement
CREATE INDEX application_keys_expires_idx ON application_keys(expires_at)
    WHERE expires_at <> ''
-- +billet:end

-- +billet:statement
CREATE TABLE application_events (
    id TEXT PRIMARY KEY NOT NULL,
    at TEXT NOT NULL,
    kind TEXT NOT NULL,
    application_id TEXT NOT NULL,
    key_id TEXT NOT NULL DEFAULT '',
    actor TEXT NOT NULL,
    detail TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX application_events_application_idx ON application_events(application_id, at)
-- +billet:end

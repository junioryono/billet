-- migration 98: applications
--
-- The twin of internal/state/migrations/0098_applications.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE applications (
    application_id text PRIMARY KEY NOT NULL,
    name text NOT NULL,
    owner_id bigint NOT NULL CHECK (owner_id > 0),
    owner_login text NOT NULL,
    owner_type text NOT NULL,
    max_contexts bigint NOT NULL CHECK (max_contexts > 0),
    max_concurrent_sessions bigint NOT NULL CHECK (max_concurrent_sessions > 0),
    max_sessions_per_minute bigint NOT NULL CHECK (max_sessions_per_minute > 0),
    created_at text NOT NULL,
    created_by text NOT NULL,
    removed_at text NOT NULL DEFAULT '',
    removed_by text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX applications_standing_name_idx ON applications(name)
    WHERE removed_at = '';
-- +billet:end

-- +billet:statement
CREATE TABLE application_keys (
    key_id text PRIMARY KEY NOT NULL,
    application_id text NOT NULL,
    key_hash text NOT NULL UNIQUE,
    display_prefix text NOT NULL,
    label text NOT NULL DEFAULT '',
    scopes text NOT NULL,
    created_at text NOT NULL,
    created_by text NOT NULL,
    expires_at text NOT NULL DEFAULT '',
    last_used_at text NOT NULL DEFAULT '',
    revoked_at text NOT NULL DEFAULT '',
    revoked_reason text NOT NULL DEFAULT '',
    revoked_by text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE INDEX application_keys_application_idx ON application_keys(application_id);
-- +billet:end

-- +billet:statement
CREATE INDEX application_keys_revoked_idx ON application_keys(revoked_at)
    WHERE revoked_at <> '';
-- +billet:end

-- +billet:statement
CREATE INDEX application_keys_expires_idx ON application_keys(expires_at)
    WHERE expires_at <> '';
-- +billet:end

-- +billet:statement
CREATE TABLE application_events (
    id text PRIMARY KEY NOT NULL,
    at text NOT NULL,
    kind text NOT NULL,
    application_id text NOT NULL,
    key_id text NOT NULL DEFAULT '',
    actor text NOT NULL,
    detail text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE INDEX application_events_application_idx ON application_events(application_id, at);
-- +billet:end

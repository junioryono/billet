-- migration 90: sealing
--
-- The twin of internal/state/migrations/0090_sealing.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE sealing_keys (
    id text PRIMARY KEY NOT NULL,
    provider text NOT NULL,
    ref text NOT NULL,
    fingerprint text NOT NULL DEFAULT '',
    state text NOT NULL,
    created_by text NOT NULL DEFAULT '',
    created_at text NOT NULL,
    retired_at text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX sealing_keys_current_idx ON sealing_keys(state)
    WHERE state = 'current';
-- +billet:end

-- +billet:statement
CREATE TABLE sealing_data_keys (
    id text PRIMARY KEY NOT NULL,
    domain text NOT NULL,
    owner text NOT NULL,
    key_id text NOT NULL,
    wrapped text NOT NULL,
    created_at text NOT NULL,
    rewrapped_at text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX sealing_data_keys_owner_idx ON sealing_data_keys(domain, owner);
-- +billet:end

-- +billet:statement
CREATE INDEX sealing_data_keys_key_idx ON sealing_data_keys(key_id);
-- +billet:end

-- +billet:statement
CREATE TABLE sealing_events (
    id text PRIMARY KEY NOT NULL,
    at text NOT NULL,
    kind text NOT NULL,
    key_id text NOT NULL DEFAULT '',
    domain text NOT NULL DEFAULT '',
    owner text NOT NULL DEFAULT '',
    actor text NOT NULL DEFAULT '',
    detail text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE INDEX sealing_events_at_idx ON sealing_events(at);
-- +billet:end

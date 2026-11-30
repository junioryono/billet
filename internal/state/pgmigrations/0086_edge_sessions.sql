-- migration 86: edge_sessions
--
-- The twin of internal/state/migrations/0086_edge_sessions.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE edge_sessions (
    session_id text PRIMARY KEY NOT NULL,
    token_hash text NOT NULL UNIQUE,
    csrf_hash text NOT NULL,
    kind text NOT NULL,
    issuer text NOT NULL,
    subject text NOT NULL,
    subject_id text NOT NULL DEFAULT '',
    display_name text NOT NULL DEFAULT '',
    created_at text NOT NULL,
    expires_at text NOT NULL,
    ended_at text NOT NULL DEFAULT '',
    ended_reason text NOT NULL DEFAULT '',
    ended_by text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE INDEX edge_sessions_ended_idx ON edge_sessions(ended_at)
    WHERE ended_at <> '';
-- +billet:end

-- +billet:statement
CREATE INDEX edge_sessions_expires_idx ON edge_sessions(expires_at);
-- +billet:end

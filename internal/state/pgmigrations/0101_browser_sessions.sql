-- migration 101: browser sessions
--
-- The twin of internal/state/migrations/0101_browser_sessions.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE browser_sessions (
    id text PRIMARY KEY NOT NULL,
    application_id text NOT NULL,
    key_id text NOT NULL DEFAULT '',
    context_id text NOT NULL DEFAULT '',
    interactive bigint NOT NULL DEFAULT 0 CHECK (interactive IN (0, 1)),
    golden_id text NOT NULL,
    state text NOT NULL,
    epoch bigint NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    compute_id text NOT NULL DEFAULT '',
    asked text NOT NULL,
    learn bigint NOT NULL DEFAULT 0 CHECK (learn IN (0, 1)),
    identity text NOT NULL DEFAULT '',
    launch text NOT NULL DEFAULT '',
    product text NOT NULL DEFAULT '',
    idle_timeout_s bigint NOT NULL CHECK (idle_timeout_s > 0),
    deadline text NOT NULL,
    start_by text NOT NULL,
    last_activity_at text NOT NULL,
    request text NOT NULL DEFAULT '',
    release_reason text NOT NULL DEFAULT '',
    requested_by text NOT NULL DEFAULT '',
    requested_at text NOT NULL DEFAULT '',
    restore_ms bigint NOT NULL DEFAULT 0 CHECK (restore_ms >= 0),
    start_ms bigint NOT NULL DEFAULT 0 CHECK (start_ms >= 0),
    created_at text NOT NULL,
    started_at text NOT NULL DEFAULT '',
    ended_at text NOT NULL DEFAULT '',
    detail text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE INDEX browser_sessions_application_idx ON browser_sessions(application_id, created_at);
-- +billet:end

-- +billet:statement
CREATE INDEX browser_sessions_open_idx ON browser_sessions(state)
    WHERE state NOT IN ('released', 'failed');
-- +billet:end

-- +billet:statement
CREATE INDEX browser_sessions_compute_idx ON browser_sessions(compute_id);
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN kind text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN runs_browsers bigint NOT NULL DEFAULT 0 CHECK (runs_browsers IN (0, 1));
-- +billet:end

-- migration 103: browser live views
--
-- The twin of internal/state/migrations/0103_browser_live_views.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE browser_live_views (
    view_id text PRIMARY KEY NOT NULL,
    session_id text NOT NULL,
    application_id text NOT NULL,
    key_id text NOT NULL,
    mode text NOT NULL,
    token_hash text NOT NULL UNIQUE,
    created_at text NOT NULL,
    expires_at text NOT NULL,
    revoked_at text NOT NULL DEFAULT '',
    revoked_by text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE INDEX browser_live_views_session_idx ON browser_live_views(session_id);
-- +billet:end

-- +billet:statement
CREATE INDEX browser_live_views_revoked_idx ON browser_live_views(revoked_at)
    WHERE revoked_at <> '';
-- +billet:end

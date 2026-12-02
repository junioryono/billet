-- migration 105: browser live views
--
-- A BROWSER SESSION'S LIVE VIEW (#1022, its backend; #1026 builds what a person sees):
-- a short-lived token an application mints for one of its sessions and hands its end
-- user, who opens the session's view with it through the edge. A token names exactly
-- one session and one mode, `view` (frames out, nothing taken in) or `input` (frames
-- out, and the pointer, keys and text of whoever holds input), closed in Go rather than
-- by a CHECK, for the reason migration 35 gives. It records the application whose
-- session it is and the key that minted it (key_id), which the edge holds every view
-- stream to, so a revoked key ends what its tokens opened.
--
-- ONLY A HASH OF A TOKEN, as application_keys (migration 98) keeps: token_hash is the
-- SHA-256 of the token the end user holds, so a copy of the ledger opens nothing.
-- expires_at bounds when a token may open a view; a view already open ends with the
-- token's revocation (revoked_at, written once, and by whom), its key's, or its
-- session's end, never with the expiry alone, since a person signing in takes minutes.
-- A session's tokens are deleted when the session ends; the edge's watch reads those
-- revoked since its last look by revoked_at.
--
-- NO FOREIGN KEYS, for the reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE browser_live_views (
    view_id TEXT PRIMARY KEY NOT NULL,
    session_id TEXT NOT NULL,
    application_id TEXT NOT NULL,
    key_id TEXT NOT NULL,
    mode TEXT NOT NULL,
    token_hash TEXT NOT NULL UNIQUE,
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    revoked_at TEXT NOT NULL DEFAULT '',
    revoked_by TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX browser_live_views_session_idx ON browser_live_views(session_id)
-- +billet:end

-- +billet:statement
CREATE INDEX browser_live_views_revoked_idx ON browser_live_views(revoked_at)
    WHERE revoked_at <> ''
-- +billet:end

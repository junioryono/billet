-- migration 86: edge_sessions
--
-- THE SESSIONS THE EDGE HANDED OUT (ADR-036): a person signed in through the
-- deployment's sign-in App or a configured OIDC issuer, and the browser holds a
-- token naming one row here.
--
-- ONLY HASHES OF WHAT THE BROWSER HOLDS. token_hash is the SHA-256 of the session
-- cookie and csrf_hash of the token a cookie-authenticated mutation carries, so a
-- copy of the ledger (an archive, a replica, a dump) signs nobody in. session_id
-- is a second random name, the one an operator lists and revokes by, and is no
-- credential. Nothing of the person's GitHub or issuer credential is here: the
-- control plane keeps that in memory only, and a session whose grant it no longer
-- holds asks the person to sign in again.
--
-- A SESSION ENDS ONCE AND STAYS ENDED. ended_at is empty while it stands, and is
-- written once, with why (signed_out, revoked, superseded) and by whom, by the
-- edge or by `billet sessions revoke` in another process; the edge reads the row
-- at every request, so a revocation is refused on the next one. kind (github or
-- oidc) and ended_reason are closed in Go rather than by a CHECK, for the reason
-- migration 35 gives: SQLite cannot extend a column CHECK in place.
--
-- The partial index serves the edge's watch for sessions ended since it last
-- looked, which ends whatever requests they authorised; it is partial because
-- almost every row that ends does so by expiring, which writes nothing. The other
-- serves the retention sweep.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE edge_sessions (
    session_id TEXT PRIMARY KEY NOT NULL,
    token_hash TEXT NOT NULL UNIQUE,
    csrf_hash TEXT NOT NULL,
    kind TEXT NOT NULL,
    issuer TEXT NOT NULL,
    subject TEXT NOT NULL,
    subject_id TEXT NOT NULL DEFAULT '',
    display_name TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    ended_at TEXT NOT NULL DEFAULT '',
    ended_reason TEXT NOT NULL DEFAULT '',
    ended_by TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX edge_sessions_ended_idx ON edge_sessions(ended_at)
    WHERE ended_at <> ''
-- +billet:end

-- +billet:statement
CREATE INDEX edge_sessions_expires_idx ON edge_sessions(expires_at)
-- +billet:end

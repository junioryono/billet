-- migration 91: edge_tokens
--
-- THE TOKENS THE EDGE'S AUTHORISATION SERVER MINTED (#517): a person signed in
-- through the sign-in App approved a client (billet's command line, or an MCP
-- client such as a hosted assistant's connector), and the client holds an access
-- token and a refresh token naming one row here. A row is one grant: it is created
-- when the client first exchanges what the person approved, and each refresh
-- rotates both tokens on the same row.
--
-- ONLY HASHES OF WHAT THE CLIENT HOLDS, as edge_sessions keeps (migration 87):
-- access_hash and refresh_hash are the SHA-256 of the tokens, so a copy of the
-- ledger authorises nobody. edge_token_retired keeps the hash of every refresh
-- token a rotation replaced, against its grant: a client presenting any of them
-- again is either replaying a stolen token or racing its own refresh, however
-- many rotations ago, and the grant is ended rather than guessed about. Its rows
-- go with their grant. token_id is the public name an operator lists and revokes
-- by. Nothing of the person's GitHub credential is here, and a token needs none:
-- what it
-- authorises (the person's own workspaces) is decided by GitHub's ids, proved
-- through the workspaces App when anything new is granted.
--
-- A GRANT ENDS ONCE AND STAYS ENDED, as a session does: ended_at is written once,
-- with why and by whom. grant_type, scope, resource and ended_reason are closed in
-- Go rather than by a CHECK, for the reason migration 35 gives.
--
-- The partial index serves the edge's watch for grants ended since it last looked,
-- which ends whatever requests they authorised; the other serves the retention
-- sweep, and the retired table's serves forgetting a grant's retired tokens.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE edge_tokens (
    token_id TEXT PRIMARY KEY NOT NULL,
    access_hash TEXT NOT NULL UNIQUE,
    access_expires_at TEXT NOT NULL,
    refresh_hash TEXT NOT NULL UNIQUE,
    client_id TEXT NOT NULL,
    client_name TEXT NOT NULL DEFAULT '',
    redirect_origin TEXT NOT NULL DEFAULT '',
    grant_type TEXT NOT NULL,
    resource TEXT NOT NULL,
    scope TEXT NOT NULL,
    subject TEXT NOT NULL,
    subject_id TEXT NOT NULL,
    display_name TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    ended_at TEXT NOT NULL DEFAULT '',
    ended_reason TEXT NOT NULL DEFAULT '',
    ended_by TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX edge_tokens_ended_idx ON edge_tokens(ended_at)
    WHERE ended_at <> ''
-- +billet:end

-- +billet:statement
CREATE INDEX edge_tokens_expires_idx ON edge_tokens(expires_at)
-- +billet:end

-- +billet:statement
CREATE TABLE edge_token_retired (
    refresh_hash TEXT PRIMARY KEY NOT NULL,
    token_id TEXT NOT NULL
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX edge_token_retired_token_idx ON edge_token_retired(token_id)
-- +billet:end

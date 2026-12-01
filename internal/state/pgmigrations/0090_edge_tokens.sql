-- migration 90: edge_tokens
--
-- The twin of internal/state/migrations/0090_edge_tokens.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE edge_tokens (
    token_id text PRIMARY KEY NOT NULL,
    access_hash text NOT NULL UNIQUE,
    access_expires_at text NOT NULL,
    refresh_hash text NOT NULL UNIQUE,
    client_id text NOT NULL,
    client_name text NOT NULL DEFAULT '',
    redirect_origin text NOT NULL DEFAULT '',
    grant_type text NOT NULL,
    resource text NOT NULL,
    scope text NOT NULL,
    subject text NOT NULL,
    subject_id text NOT NULL,
    display_name text NOT NULL DEFAULT '',
    created_at text NOT NULL,
    expires_at text NOT NULL,
    ended_at text NOT NULL DEFAULT '',
    ended_reason text NOT NULL DEFAULT '',
    ended_by text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE INDEX edge_tokens_ended_idx ON edge_tokens(ended_at)
    WHERE ended_at <> '';
-- +billet:end

-- +billet:statement
CREATE INDEX edge_tokens_expires_idx ON edge_tokens(expires_at);
-- +billet:end

-- +billet:statement
CREATE TABLE edge_token_retired (
    refresh_hash text PRIMARY KEY NOT NULL,
    token_id text NOT NULL
);
-- +billet:end

-- +billet:statement
CREATE INDEX edge_token_retired_token_idx ON edge_token_retired(token_id);
-- +billet:end

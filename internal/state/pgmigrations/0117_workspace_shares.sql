-- migration 117: workspace shares
--
-- The twin of internal/state/migrations/0117_workspace_shares.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE workspace_shares (
    workspace_id text NOT NULL CHECK (length(workspace_id) > 0),
    grant_id text NOT NULL CHECK (length(grant_id) > 0),
    grantee_kind text NOT NULL CHECK (grantee_kind IN ('person', 'writers')),
    grantee_id bigint NOT NULL CHECK (grantee_id >= 0),
    grantee_login text NOT NULL DEFAULT '',
    role text NOT NULL CHECK (role IN ('viewer', 'collaborator')),
    granted_by_id bigint NOT NULL CHECK (granted_by_id >= 0),
    granted_by text NOT NULL,
    granted_at text NOT NULL,
    updated_at text NOT NULL,
    CHECK ((grantee_kind = 'person' AND grantee_id > 0) OR (grantee_kind = 'writers' AND grantee_id = 0)),
    PRIMARY KEY (workspace_id, grantee_kind, grantee_id)
);
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_shares_grantee_idx ON workspace_shares(grantee_id)
    WHERE grantee_kind = 'person';
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_share_events (
    id text PRIMARY KEY NOT NULL,
    at text NOT NULL,
    workspace_id text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('grant', 'change', 'revoke')),
    grantee_kind text NOT NULL,
    grantee_id bigint NOT NULL,
    grantee_login text NOT NULL DEFAULT '',
    role text NOT NULL,
    actor_id bigint NOT NULL,
    actor text NOT NULL
);
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_share_events_workspace_idx ON workspace_share_events(workspace_id, at);
-- +billet:end

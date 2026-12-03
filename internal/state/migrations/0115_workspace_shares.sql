-- migration 115: workspace shares
--
-- A WORKSPACE SHARED WITH TEAMMATES (#1322). An owner lets one person, by GitHub's id
-- for them, or everyone GitHub says may write the workspace's repository, reach the
-- workspace at a role: viewer (the workspace and its previews) or collaborator (a
-- terminal too). A row grants nothing on its own: the control plane proves its grantee
-- again through the repository's workspaces App at every use, and the edge ends a
-- preview or a terminal a share authorised once its row no longer permits it.
--
-- workspace_shares is one row per grantee: grant_id names the grant, made at its insert
-- and kept by a change of role, so a share revoked and granted again is another grant
-- whatever the clock said; grantee_kind person with the grantee's
-- GitHub id and the login it resolved from when the share was made, or writers with
-- an id of 0 and no login, at most one of those a workspace by the primary key. A
-- revocation deletes the row, so what stands is what is read. role and grantee_kind
-- are closed by CHECKs here because nothing is ever added to either without a new
-- record of what it may do.
--
-- workspace_share_events is the audit: each grant, change of role and revocation, with
-- who did it (the owner by GitHub's id and login, or an operator by name with an id of
-- 0), kept as long as the ledger is. Its rows name people by GitHub's id and the login
-- recorded, and carry no credential.
--
-- The index on grantee_id serves "shared with me", the person's own list by id.
--
-- NO FOREIGN KEYS, for the reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE workspace_shares (
    workspace_id TEXT NOT NULL CHECK (length(workspace_id) > 0),
    grant_id TEXT NOT NULL CHECK (length(grant_id) > 0),
    grantee_kind TEXT NOT NULL CHECK (grantee_kind IN ('person', 'writers')),
    grantee_id INTEGER NOT NULL CHECK (grantee_id >= 0),
    grantee_login TEXT NOT NULL DEFAULT '',
    role TEXT NOT NULL CHECK (role IN ('viewer', 'collaborator')),
    granted_by_id INTEGER NOT NULL CHECK (granted_by_id >= 0),
    granted_by TEXT NOT NULL,
    granted_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    CHECK ((grantee_kind = 'person' AND grantee_id > 0) OR (grantee_kind = 'writers' AND grantee_id = 0)),
    PRIMARY KEY (workspace_id, grantee_kind, grantee_id)
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_shares_grantee_idx ON workspace_shares(grantee_id)
    WHERE grantee_kind = 'person'
-- +billet:end

-- +billet:statement
CREATE TABLE workspace_share_events (
    id TEXT PRIMARY KEY NOT NULL,
    at TEXT NOT NULL,
    workspace_id TEXT NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('grant', 'change', 'revoke')),
    grantee_kind TEXT NOT NULL,
    grantee_id INTEGER NOT NULL,
    grantee_login TEXT NOT NULL DEFAULT '',
    role TEXT NOT NULL,
    actor_id INTEGER NOT NULL,
    actor TEXT NOT NULL
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_share_events_workspace_idx ON workspace_share_events(workspace_id, at)
-- +billet:end

-- migration 109: workspace compute homes
--
-- The twin of internal/state/migrations/0109_workspace_compute_homes.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE workspace_compute_homes (
    compute_id text NOT NULL CHECK (length(compute_id) > 0),
    place text NOT NULL CHECK (length(place) > 0),
    workspace_id text NOT NULL DEFAULT '',
    backend text NOT NULL CHECK (backend = 'cephfs'),
    owner_org bigint NOT NULL CHECK (owner_org > 0),
    owner_user bigint NOT NULL CHECK (owner_user > 0),
    entity text NOT NULL CHECK (length(entity) > 0),
    state text NOT NULL CHECK (state IN ('owed', 'revoked')),
    recorded_at text NOT NULL,
    revoked_at text NOT NULL DEFAULT '',
    PRIMARY KEY (compute_id, place)
);
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_compute_homes_owed_idx ON workspace_compute_homes(compute_id)
    WHERE state = 'owed';
-- +billet:end

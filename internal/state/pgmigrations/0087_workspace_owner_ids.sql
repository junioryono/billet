-- migration 87: workspace_owner_ids, for PostgreSQL
--
-- The twin of migrations/0087_workspace_owner_ids.sql, which says why. Everything
-- between the markers below is PUBLISHED BYTES; the prose is not. Reformat one tab
-- and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN owner_id bigint NOT NULL DEFAULT 0 CHECK (owner_id >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN organisation_id bigint NOT NULL DEFAULT 0 CHECK (organisation_id >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN repository_id bigint NOT NULL DEFAULT 0 CHECK (repository_id >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN repository_id bigint NOT NULL DEFAULT 0 CHECK (repository_id >= 0);
-- +billet:end

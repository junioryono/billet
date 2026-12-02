-- migration 107: workspace_forks
--
-- The twin of internal/state/migrations/0107_workspace_forks.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE nodes ADD COLUMN forks_workspaces bigint NOT NULL DEFAULT 0 CHECK (forks_workspaces IN (0, 1));
-- +billet:end
-- +billet:statement
UPDATE nodes SET forks_workspaces = suspends_workspaces;
-- +billet:end

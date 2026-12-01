-- migration 93: workspace_suspends
--
-- The twin of internal/state/migrations/0093_workspace_suspends.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE nodes ADD COLUMN suspends_workspaces bigint NOT NULL DEFAULT 0 CHECK (suspends_workspaces IN (0, 1));
-- +billet:end

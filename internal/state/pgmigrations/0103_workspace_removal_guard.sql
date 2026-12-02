-- migration 103: workspace_removal_guard
--
-- The twin of internal/state/migrations/0102_workspace_removal_guard.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN request_guarded bigint NOT NULL DEFAULT 0 CHECK (request_guarded IN (0,1));
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN removal_refusal text NOT NULL DEFAULT '';
-- +billet:end

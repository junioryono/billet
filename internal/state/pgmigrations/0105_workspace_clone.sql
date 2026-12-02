-- migration 105: workspace_clone
--
-- The twin of internal/state/migrations/0105_workspace_clone.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN ref text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN clone_state text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN clone_refusal text NOT NULL DEFAULT '';
-- +billet:end

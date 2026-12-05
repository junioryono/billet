-- migration 122: workspace_home_persist_refusal
--
-- The twin of internal/state/migrations/0122_workspace_home_persist_refusal.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN home_persist_refusal text NOT NULL DEFAULT '';
-- +billet:end

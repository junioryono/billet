-- migration 100: workspace_secrets_refusal
--
-- The twin of internal/state/migrations/0100_workspace_secrets_refusal.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN secrets_refusal text NOT NULL DEFAULT '';
-- +billet:end

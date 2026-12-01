-- migration 97: workspace_token_refusal
--
-- The twin of internal/state/migrations/0097_workspace_token_refusal.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE workspaces ADD COLUMN token_refusal text NOT NULL DEFAULT '';
-- +billet:end

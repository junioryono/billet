-- migration 91: workspace_network, for PostgreSQL
--
-- The twin of migrations/0089_workspace_network.sql, which says why. Everything
-- between the markers below is PUBLISHED BYTES; the prose is not. Reformat one tab
-- and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN network text NOT NULL DEFAULT '';
-- +billet:end

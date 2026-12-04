-- migration 120: node_own_address
--
-- The twin of internal/state/migrations/0120_node_own_address.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE nodes ADD COLUMN own_address text NOT NULL DEFAULT '' CHECK (own_address IN ('', 'yes', 'no', 'could-not-tell'));
-- +billet:end

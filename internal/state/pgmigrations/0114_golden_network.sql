-- migration 114: golden network
--
-- The twin of internal/state/migrations/0114_golden_network.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN network text NOT NULL DEFAULT '';
-- +billet:end

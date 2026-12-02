-- migration 109: node upgrade claims
--
-- The twin of internal/state/migrations/0109_node_upgrade_claims.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE nodes ADD COLUMN upgrade_claim text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN upgrade_claim_epoch bigint NOT NULL DEFAULT 0 CHECK (upgrade_claim_epoch >= 0);
-- +billet:end

-- migration 115: golden application
--
-- The twin of internal/state/migrations/0115_golden_application.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN application text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN application_commit text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN application_digest text NOT NULL DEFAULT '';
-- +billet:end

-- migration 114: application embed origins
--
-- The twin of internal/state/migrations/0113_application_embed_origins.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE applications ADD COLUMN embed_origins text NOT NULL DEFAULT '';
-- +billet:end

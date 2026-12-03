-- migration 118: golden_components
--
-- The twin of internal/state/migrations/0118_golden_components.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE goldens ADD COLUMN components text;
-- +billet:end

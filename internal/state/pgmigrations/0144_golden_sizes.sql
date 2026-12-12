-- migration 144: golden_sizes
--
-- The twin of internal/state/migrations/0144_golden_sizes.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE goldens ADD COLUMN sizes text NOT NULL DEFAULT '';
-- +billet:end

-- migration 128: golden_barrier_revision
--
-- The twin of internal/state/migrations/0128_golden_barrier_revision.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE goldens ADD COLUMN barrier_revision bigint NOT NULL DEFAULT 0 CHECK (barrier_revision >= 0);
-- +billet:end

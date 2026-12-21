-- migration 178: golden_family_owed
--
-- The twin of internal/state/migrations/0178_golden_family_owed.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN family_owed bigint NOT NULL DEFAULT 0 CHECK (family_owed IN (0, 1));
-- +billet:end

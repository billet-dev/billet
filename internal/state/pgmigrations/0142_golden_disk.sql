-- migration 142: golden_disk
--
-- The twin of internal/state/migrations/0142_golden_disk.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE goldens ADD COLUMN root_bytes bigint NOT NULL DEFAULT 0 CHECK (root_bytes >= 0);
-- +billet:end

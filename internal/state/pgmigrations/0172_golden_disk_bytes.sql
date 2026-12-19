-- migration 172: golden_disk_bytes
--
-- The twin of internal/state/migrations/0172_golden_disk_bytes.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN disk_bytes bigint NOT NULL DEFAULT 0 CHECK (disk_bytes >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN suspension_held bigint NOT NULL DEFAULT 0 CHECK (suspension_held IN (0, 1));
-- +billet:end

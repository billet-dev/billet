-- migration 170: workspace_volume_reserved
--
-- The twin of internal/state/migrations/0170_workspace_volume_reserved.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN reserved_volume_bytes bigint NOT NULL DEFAULT 0 CHECK (reserved_volume_bytes >= 0);
-- +billet:end

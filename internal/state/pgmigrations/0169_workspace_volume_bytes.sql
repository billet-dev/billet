-- migration 169: workspace_volume_bytes
--
-- The twin of internal/state/migrations/0169_workspace_volume_bytes.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE nodes ADD COLUMN workspace_volume_bytes bigint NOT NULL DEFAULT 0 CHECK (workspace_volume_bytes >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN volume_bytes bigint NOT NULL DEFAULT 0 CHECK (volume_bytes >= 0);
-- +billet:end

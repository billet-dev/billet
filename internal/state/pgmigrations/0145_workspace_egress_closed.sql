-- migration 145: workspace_egress_closed
--
-- The twin of internal/state/migrations/0145_workspace_egress_closed.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN egress_closed text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN egress_closed_since text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN egress_closed_compute text NOT NULL DEFAULT '';
-- +billet:end

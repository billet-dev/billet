-- migration 141: workspace_start_waiting
--
-- The twin of internal/state/migrations/0141_workspace_start_waiting.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN start_waiting text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN start_waiting_since text NOT NULL DEFAULT '';
-- +billet:end

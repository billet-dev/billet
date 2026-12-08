-- migration 131: workspace_suspend_holders
--
-- The twin of internal/state/migrations/0131_workspace_suspend_holders.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN request_end_holders bigint NOT NULL DEFAULT 0 CHECK (request_end_holders IN (0,1));
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN suspend_holders text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN suspend_ended_holders text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_generations ADD COLUMN ended_holders text NOT NULL DEFAULT '';
-- +billet:end

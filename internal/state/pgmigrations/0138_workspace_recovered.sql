-- migration 138: workspace_recovered
--
-- The twin of internal/state/migrations/0138_workspace_recovered.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN recovered_at text NOT NULL DEFAULT '';
-- +billet:end

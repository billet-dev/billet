-- migration 143: workspace_suspend_refusal
--
-- The twin of internal/state/migrations/0143_workspace_suspend_refusal.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE workspaces ADD COLUMN suspend_refusal text NOT NULL DEFAULT '';
-- +billet:end

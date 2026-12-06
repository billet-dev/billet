-- The twin of internal/state/migrations/0126_schedule_run_publish.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN pr_by text NOT NULL DEFAULT '' CHECK (pr_by IN ('', 'billet', 'found'));
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN publish text NOT NULL DEFAULT '' CHECK (publish IN ('', 'opened', 'found', 'refused', 'unread'));
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN publish_detail text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN publish_since text NOT NULL DEFAULT '';
-- +billet:end

-- migration 136: schedule_attribution
--
-- The twin of internal/state/migrations/0136_schedule_attribution.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN made_by_client text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN made_own_hand bigint NOT NULL DEFAULT 0 CHECK (made_own_hand IN (0,1));
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN changed_by_client text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN changed_own_hand bigint NOT NULL DEFAULT 0 CHECK (changed_own_hand IN (0,1));
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_task_requests ADD COLUMN decided_by_client text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_task_requests ADD COLUMN decided_own_hand bigint NOT NULL DEFAULT 0 CHECK (decided_own_hand IN (0,1));
-- +billet:end

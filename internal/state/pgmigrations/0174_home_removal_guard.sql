-- The twin of internal/state/migrations/0174_home_removal_guard.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE home_removals ADD COLUMN generation text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE home_removals ADD COLUMN guarded bigint NOT NULL DEFAULT 0 CHECK (guarded IN (0, 1));
-- +billet:end

-- The twin of internal/state/migrations/0167_home_removal_target.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE home_removals ADD COLUMN target text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE home_removals ADD COLUMN phase text NOT NULL DEFAULT 'admitted';
-- +billet:end

-- +billet:statement
ALTER TABLE home_removals ADD COLUMN attempted_until text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE home_removals ADD COLUMN authority text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE home_removals ADD COLUMN revoking_at text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE home_removals ADD COLUMN revoke_until text NOT NULL DEFAULT '';
-- +billet:end

-- migration 177: golden_family_owed
--
-- The twin of internal/state/migrations/0177_golden_family_owed.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN family_owed bigint NOT NULL DEFAULT 0 CHECK (family_owed IN (0, 1));
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN family_tried_at text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
CREATE INDEX goldens_family_owed_idx ON goldens(family_tried_at, created_at, id)
 WHERE state = 'failed' AND family_owed = 1;
-- +billet:end

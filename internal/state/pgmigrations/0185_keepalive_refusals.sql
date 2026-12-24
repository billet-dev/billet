-- migration 185: keepalive_refusals (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the columns are for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
ALTER TABLE browser_keepalive_schedules ADD COLUMN refused_slot text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE browser_keepalive_schedules ADD COLUMN refused_at text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE idle_missed_reads ADD COLUMN held_room text NOT NULL DEFAULT '';
-- +billet:end

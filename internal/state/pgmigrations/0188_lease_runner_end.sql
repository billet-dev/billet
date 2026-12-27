-- migration 188: lease_runner_end (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the columns are for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
ALTER TABLE leases ADD COLUMN runner_end text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE leases ADD COLUMN runner_end_id bigint NOT NULL DEFAULT 0;
-- +billet:end

-- +billet:statement
ALTER TABLE leases ADD COLUMN runner_ended_at text NOT NULL DEFAULT '';
-- +billet:end

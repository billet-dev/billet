-- migration 161: node_egress (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the table and the column are for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE node_egress (
    node text PRIMARY KEY NOT NULL,
    address text NOT NULL,
    measured_at text NOT NULL,
    session_id text NOT NULL
);
-- +billet:end

-- +billet:statement
ALTER TABLE browser_sessions ADD COLUMN egress_preference text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
UPDATE browser_sessions SET egress_preference = 'not_recorded';
-- +billet:end

-- migration 156: browser_session_egress (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the table is for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE browser_session_egress (
    session_id text PRIMARY KEY NOT NULL,
    probe text NOT NULL UNIQUE,
    address text NOT NULL DEFAULT '',
    created_at text NOT NULL,
    measured_at text NOT NULL DEFAULT ''
);
-- +billet:end

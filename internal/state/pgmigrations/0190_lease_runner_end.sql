-- migration 190: lease_runner_end (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the columns are for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE lease_runner_ends (
	lease_id  text PRIMARY KEY CHECK (lease_id <> ''),
	cause     text NOT NULL CHECK (cause IN ('completed', 'removed')),
	runner_id bigint NOT NULL CHECK (runner_id >= 0),
	ended_at  text NOT NULL CHECK (ended_at <> ''),
	CHECK (cause = 'completed' OR runner_id > 0)
);
-- +billet:end

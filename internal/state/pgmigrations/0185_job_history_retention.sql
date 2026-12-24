-- migration 185: job_history_retention
--
-- The twin of internal/state/migrations/0185_job_history_retention.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE usage_confirmed (
	id           bigint PRIMARY KEY CHECK (id = 1),
	usage_seq    bigint NOT NULL CHECK (usage_seq > 0),
	lease_id     text NOT NULL CHECK (lease_id <> ''),
	usage_mark   text NOT NULL,
	confirmed_at text NOT NULL CHECK (confirmed_at <> '')
);
-- +billet:end

-- +billet:statement
CREATE TABLE job_history_trims (
	id               bigint PRIMARY KEY CHECK (id = 1),
	jobs             bigint NOT NULL CHECK (jobs > 0),
	first_at         text NOT NULL CHECK (first_at <> ''),
	last_at          text NOT NULL CHECK (last_at <> ''),
	finished_through text NOT NULL CHECK (finished_through <> ''),
	usage_through    bigint NOT NULL CHECK (usage_through > 0)
);
-- +billet:end

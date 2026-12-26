-- migration 184: idle_missed
--
-- The twin of internal/state/migrations/0184_idle_missed.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE idle_missed (
	kind       text NOT NULL CHECK (kind IN ('wake', 'keep_alive')),
	ref        text NOT NULL CHECK (ref <> ''),
	missed     bigint NOT NULL CHECK (missed > 0),
	due_at     text NOT NULL,
	error_code text NOT NULL,
	found_at   text NOT NULL CHECK (found_at <> ''),
	PRIMARY KEY (kind, ref)
);
-- +billet:end

-- +billet:statement
CREATE TABLE idle_missed_reads (
	id              bigint PRIMARY KEY CHECK (id = 1),
	slots_through   text NOT NULL DEFAULT '',
	queue_read_at   text NOT NULL DEFAULT '',
	queue_failed_at text NOT NULL DEFAULT ''
);
-- +billet:end

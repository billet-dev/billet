-- migration 184: idle_missed
--
-- WHAT A HOST THAT STOPS WHEN IDLE MISSED, FOUND WHEN ITS CONTROL PLANE RUNS AGAIN (#2256). A browser
-- deployment that stops its own host is started again by a schedule it wrote. A schedule whose start
-- keeps failing lands in the deployment's dead-letter queue, and a keep-alive's slot that comes due on a
-- host that is down fires late. Nothing on a stopped host can say either, so the control plane that runs
-- next records them here, and a record is what status shows and what an alert is raised from.
--
-- One row a finding, by its kind and what names it: a wake by its schedule's name, which one stop wrote and
-- which fires once, so its message read twice is one finding; late slots by the moment they were counted up
-- to. missed is how many, due_at when the wake or the earliest slot was due (empty for a wake whose message
-- named no time), and error_code the code AWS gave, empty where it is not one billet will repeat.
--
-- idle_missed_reads is one row: slots_through is the moment up to which slots were a running control plane's
-- to fire, or have been counted as missed, so a slot left waiting across two starts is counted once and one
-- a running control plane held back is never counted; queue_read_at is when the queue was last read to its end and
-- queue_failed_at when a read after that failed, empty for none, since a queue that cannot be read is not
-- one holding nothing.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE idle_missed (
	kind       TEXT NOT NULL CHECK (kind IN ('wake', 'keep_alive')),
	ref        TEXT NOT NULL CHECK (ref <> ''),
	missed     INTEGER NOT NULL CHECK (missed > 0),
	due_at     TEXT NOT NULL,
	error_code TEXT NOT NULL,
	found_at   TEXT NOT NULL CHECK (found_at <> ''),
	PRIMARY KEY (kind, ref)
) STRICT
-- +billet:end

-- +billet:statement
CREATE TABLE idle_missed_reads (
	id              INTEGER PRIMARY KEY CHECK (id = 1),
	slots_through   TEXT NOT NULL DEFAULT '',
	queue_read_at   TEXT NOT NULL DEFAULT '',
	queue_failed_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

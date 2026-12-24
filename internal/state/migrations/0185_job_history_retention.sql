-- migration 185: job_history_retention
--
-- WHAT DELETING OLD JOBS NEEDS REMEMBERED (#2519). server.job_history_retention deletes a finished job's
-- whole record, and the usage export reads those records with a cursor only its consumer holds.
--
-- usage_confirmed is one row: the last cursor a consumer said it stored everything up to, and when it said
-- so. A job goes only below that number, never at it: resuming from a cursor proves the cursor's own record.
--
-- job_history_trims is one row: how many jobs were deleted in all, when first and last, the latest finish
-- among them, and the highest usage number among them. It is how a command tells a record this deployment
-- deleted from one a restored ledger never had.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE usage_confirmed (
	id           INTEGER PRIMARY KEY CHECK (id = 1),
	usage_seq    INTEGER NOT NULL CHECK (usage_seq > 0),
	lease_id     TEXT NOT NULL CHECK (lease_id <> ''),
	usage_mark   TEXT NOT NULL,
	confirmed_at TEXT NOT NULL CHECK (confirmed_at <> '')
) STRICT
-- +billet:end

-- +billet:statement
CREATE TABLE job_history_trims (
	id               INTEGER PRIMARY KEY CHECK (id = 1),
	jobs             INTEGER NOT NULL CHECK (jobs > 0),
	first_at         TEXT NOT NULL CHECK (first_at <> ''),
	last_at          TEXT NOT NULL CHECK (last_at <> ''),
	finished_through TEXT NOT NULL CHECK (finished_through <> ''),
	usage_through    INTEGER NOT NULL CHECK (usage_through > 0)
) STRICT
-- +billet:end

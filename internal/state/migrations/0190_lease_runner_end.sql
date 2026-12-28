-- migration 190: lease_runner_end
--
-- PROOF THAT A LEASE'S OWN RUNNER IS OVER (#2665), so that a node process which adopted the machine from one that
-- crashed can be told to end it. cause is 'completed' when GitHub's completion named this lease's runner, and
-- 'removed' when GitHub accepted the DELETE of this runner's id, which it refuses while the runner has a job. No row is
-- could-not-tell: a completion found by its request number, a runner GitHub no longer lists, and leases.deregistered,
-- which is set for both of those, prove nothing of this lease's runner.
--
-- runner_id is GitHub's id of that runner, zero when a completion carried none. Written once: the first proof stands.
--
-- A TABLE OF ITS OWN, never columns of leases: SQLite reads all of a STRICT table to add a column to it, and leases has
-- a row for every job (#2598).
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE lease_runner_ends (
	lease_id  TEXT PRIMARY KEY CHECK (lease_id <> ''),
	cause     TEXT NOT NULL CHECK (cause IN ('completed', 'removed')),
	runner_id INTEGER NOT NULL CHECK (runner_id >= 0),
	ended_at  TEXT NOT NULL CHECK (ended_at <> ''),
	CHECK (cause = 'completed' OR runner_id > 0)
) STRICT
-- +billet:end

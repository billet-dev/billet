-- migration 188: lease_runner_end
--
-- PROOF THAT A LEASE'S OWN RUNNER IS OVER (#2665), so that a node process which adopted the machine from one that
-- crashed can be told to end it. runner_end is 'completed' when GitHub's completion named this lease's runner, and
-- 'removed' when GitHub accepted the DELETE of this runner's id, which it refuses while the runner has a job. It is
-- empty for everything else, and empty is could-not-tell: a completion found by its request number, a runner GitHub no
-- longer lists, and leases.deregistered, which is set for both of those, prove nothing of this lease's runner.
--
-- runner_end_id is GitHub's id of that runner, zero when a completion carried none. Written once: the first proof stands.
-- They are on the lease's row so that they go when it does.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE leases ADD COLUMN runner_end TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE leases ADD COLUMN runner_end_id INTEGER NOT NULL DEFAULT 0
-- +billet:end

-- +billet:statement
ALTER TABLE leases ADD COLUMN runner_ended_at TEXT NOT NULL DEFAULT ''
-- +billet:end

-- migration 126: schedule_run_publish
--
-- WHAT BILLET DID TO PUBLISH A FINISHED SCHEDULED RUN'S BRANCH (#1321). A finished run's
-- agent never handles a credential: billet pushes the run's branch through its guest and
-- opens its pull request through the workspaces App, and the run's record says what came of
-- it, so a run reads as one billet opened a pull request for, one whose branch already had an
-- open one, one billet refused to publish and why, or one it could not tell about.
--
-- pr_by is who opened the pull request the run records: 'billet' only from GitHub's own 201
-- to billet's open, 'found' for one GitHub already had open for the branch, '' for none.
-- publish is what billet's publish came to: 'opened', 'found', 'refused' (publish_detail
-- names why, from a closed set), 'unread' (GitHub or the guest could not answer within the
-- bound), '' for a run billet never published (one that did not finish, or one ended before
-- this). publish_since is when the publish began, RFC 3339, '' before: what bounds how long
-- a run is held in ending while its publish cannot be told.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN pr_by TEXT NOT NULL DEFAULT '' CHECK (pr_by IN ('', 'billet', 'found'))
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN publish TEXT NOT NULL DEFAULT '' CHECK (publish IN ('', 'opened', 'found', 'refused', 'unread'))
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN publish_detail TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN publish_since TEXT NOT NULL DEFAULT ''
-- +billet:end

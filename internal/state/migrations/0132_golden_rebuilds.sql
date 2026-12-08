-- migration 132: golden_rebuilds
--
-- A REPOSITORY'S GOLDEN REBUILT WHEN ITS DEFAULT BRANCH CHANGES WHAT IT WAS BUILT FROM (#1588),
-- as the repository's .billet/golden.yaml opts in to and server.workspaces.goldens allows.
--
-- goldens.rebuild is the opt-in a golden was built with, the canonical encoding of the
-- declaration's rebuild block (goldenspec.Rebuild), '' for none: the paths that say it is stale
-- and its cadence. It is kept beside the declaration, not in it, because the declaration is what
-- the node and the guest are handed and a rebuild is the control plane's alone.
--
-- golden_rebuilds is one row a repository, by GitHub's id, and the one place a rebuild is
-- decided. head, head_etag and head_seen_at are what the last poll read of the default branch,
-- written only when they change, and poll_detail why the last poll could not tell, '' when it
-- could. queued_commit is a rebuild owed, at the head that made it owed, for queued_reason
-- (changed, truncated or cadence: a closed set in Go, not a CHECK, for the reason migration 35
-- gives), '' for none; a newer head overwrites it. queued_against is the golden that was its
-- repository's newest when the rebuild was owed: one owed against a golden no longer the newest
-- (another published since, an operator's or a rebuild's) is dropped and decided again, never
-- built for a change a newer golden already holds. building_golden is the golden its rebuild is
-- building, '' for none, inserted IN THE TRANSACTION THAT SETS IT, so a controller that stops
-- between the two never asks a repository's rebuild twice; replaces is the golden that was its
-- repository's newest when it was asked, which is retired once the rebuild is published. One
-- building a repository; started_at is when the last one was asked, which min_interval and a
-- cadence count from. last_golden, last_outcome (published, superseded, failed or refused), last_detail and
-- last_at are what became of the last; failed_head is the head whose rebuild failed, which a
-- change at that same head does not ask again.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN rebuild TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
CREATE TABLE golden_rebuilds (
    repository_id INTEGER PRIMARY KEY NOT NULL CHECK (repository_id > 0),
    scope TEXT NOT NULL,
    head TEXT NOT NULL DEFAULT '',
    head_etag TEXT NOT NULL DEFAULT '',
    head_seen_at TEXT NOT NULL DEFAULT '',
    poll_detail TEXT NOT NULL DEFAULT '',
    queued_commit TEXT NOT NULL DEFAULT '',
    queued_reason TEXT NOT NULL DEFAULT '',
    queued_at TEXT NOT NULL DEFAULT '',
    queued_against TEXT NOT NULL DEFAULT '',
    building_golden TEXT NOT NULL DEFAULT '',
    replaces TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL DEFAULT '',
    last_golden TEXT NOT NULL DEFAULT '',
    last_outcome TEXT NOT NULL DEFAULT '',
    last_detail TEXT NOT NULL DEFAULT '',
    last_at TEXT NOT NULL DEFAULT '',
    failed_head TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

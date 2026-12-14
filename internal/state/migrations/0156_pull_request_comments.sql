-- migration 156: pull_request_comments
--
-- A PULL REQUEST'S COMMENT OF ITS OWN JOBS (#519). Four tables, none a column of
-- job_history.
--
-- run_pull_request_reads is each run whose pull requests GitHub's record of it was
-- read for: the repository-id sweep reads that record through the runner App to prove a
-- run's ids, and records what it lists of the run's pull requests in the same write. A
-- run with no row here was NOT READ, which is never "it belongs to no pull request": a
-- run proved before this migration, or whose record's list could not be read, has none.
--
-- run_pull_requests is each pull request that record listed, by its number and its base
-- repository's id, both GitHub's; a run read and listing none has its read and no row.
-- A job is in a pull request's comment only where its proved repository id is the
-- comment's repository, its run lists the pull request, and that listing's base
-- repository is the same id, so no comment ever names another repository's job.
--
-- A run's pull requests are keyed by their number AND their base repository's id, since a
-- number is its own repository's; a later read of the same run replaces what it listed.
--
-- pull_request_comments is billet's one comment on a pull request, by its repository's
-- id and its number: the comment GitHub said billet wrote, the digest of the body
-- written and when; the App that wrote it, or was asked to, by its target's GitHub path
-- and its App's id (a target's name can be renamed, and its App replaced under it); the
-- soonest it is looked at again (next_at: pull requests are looked at in its order, a
-- minute after any look, an hour for one the App does not reach); two counters, the first
-- raised by every later read of a run that listed its pull request and the second the
-- first's value a look read before it read the jobs and then settled, so the comment is
-- stale while the first is ahead and a read racing a look leaves it so; and when billet
-- last asked GitHub to create it (create_asked_at), written under the controller's fence
-- BEFORE the create is sent, so a successor that finds it and no comment waits rather
-- than create a second, and an unanswered one is looked at by itself.
--
-- pull_request_comment_refusals is every body GitHub refused for a pull request, by its
-- digest: none of them is sent again.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE run_pull_request_reads (
    repository_id INTEGER NOT NULL CHECK (repository_id > 0),
    run_id INTEGER NOT NULL CHECK (run_id > 0),
    read_at TEXT NOT NULL,
    PRIMARY KEY (repository_id, run_id)
) STRICT
-- +billet:end

-- +billet:statement
CREATE TABLE run_pull_requests (
    repository_id INTEGER NOT NULL CHECK (repository_id > 0),
    run_id INTEGER NOT NULL CHECK (run_id > 0),
    number INTEGER NOT NULL CHECK (number > 0),
    base_repository_id INTEGER NOT NULL CHECK (base_repository_id > 0),
    PRIMARY KEY (repository_id, run_id, number, base_repository_id)
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX run_pull_requests_base ON run_pull_requests (base_repository_id, number)
-- +billet:end

-- +billet:statement
CREATE TABLE pull_request_comments (
    repository_id INTEGER NOT NULL CHECK (repository_id > 0),
    number INTEGER NOT NULL CHECK (number > 0),
    comment_id INTEGER NOT NULL DEFAULT 0 CHECK (comment_id >= 0),
    body_hash TEXT NOT NULL DEFAULT '',
    written_at TEXT NOT NULL DEFAULT '',
    target_path TEXT NOT NULL DEFAULT '',
    app_id INTEGER NOT NULL DEFAULT 0 CHECK (app_id >= 0),
    next_at TEXT NOT NULL DEFAULT '',
    stale_revision INTEGER NOT NULL DEFAULT 0 CHECK (stale_revision >= 0),
    settled_revision INTEGER NOT NULL DEFAULT 0 CHECK (settled_revision >= 0),
    create_asked_at TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (repository_id, number)
) STRICT
-- +billet:end

-- +billet:statement
CREATE TABLE pull_request_comment_refusals (
    repository_id INTEGER NOT NULL CHECK (repository_id > 0),
    number INTEGER NOT NULL CHECK (number > 0),
    body_hash TEXT NOT NULL,
    refused_at TEXT NOT NULL,
    PRIMARY KEY (repository_id, number, body_hash)
) STRICT
-- +billet:end

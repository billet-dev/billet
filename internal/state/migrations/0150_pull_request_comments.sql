-- migration 150: pull_request_comments
--
-- A PULL REQUEST'S COMMENT OF ITS OWN JOBS (#519). Three tables, none a column of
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
-- pull_request_comments is billet's one comment on a pull request, by its repository's
-- id and its number: the comment GitHub said billet wrote, the digest of the body
-- written, when, and the digest of a body GitHub refused, which is not sent again.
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
    PRIMARY KEY (repository_id, run_id, number)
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
    refused_hash TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (repository_id, number)
) STRICT
-- +billet:end

-- migration 156: pull_request_comments, for PostgreSQL
--
-- The twin of internal/state/migrations/0156_pull_request_comments.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE run_pull_request_reads (
    repository_id bigint NOT NULL CHECK (repository_id > 0),
    run_id bigint NOT NULL CHECK (run_id > 0),
    read_at text NOT NULL,
    PRIMARY KEY (repository_id, run_id)
);
-- +billet:end

-- +billet:statement
CREATE TABLE run_pull_requests (
    repository_id bigint NOT NULL CHECK (repository_id > 0),
    run_id bigint NOT NULL CHECK (run_id > 0),
    number bigint NOT NULL CHECK (number > 0),
    base_repository_id bigint NOT NULL CHECK (base_repository_id > 0),
    PRIMARY KEY (repository_id, run_id, number, base_repository_id)
);
-- +billet:end

-- +billet:statement
CREATE INDEX run_pull_requests_base ON run_pull_requests (base_repository_id, number);
-- +billet:end

-- +billet:statement
CREATE TABLE pull_request_comments (
    repository_id bigint NOT NULL CHECK (repository_id > 0),
    number bigint NOT NULL CHECK (number > 0),
    comment_id bigint NOT NULL DEFAULT 0 CHECK (comment_id >= 0),
    body_hash text NOT NULL DEFAULT '',
    written_at text NOT NULL DEFAULT '',
    target_path text NOT NULL DEFAULT '',
    app_id bigint NOT NULL DEFAULT 0 CHECK (app_id >= 0),
    next_at text NOT NULL DEFAULT '',
    stale_revision bigint NOT NULL DEFAULT 0 CHECK (stale_revision >= 0),
    settled_revision bigint NOT NULL DEFAULT 0 CHECK (settled_revision >= 0),
    create_asked_at text NOT NULL DEFAULT '',
    PRIMARY KEY (repository_id, number)
);
-- +billet:end

-- +billet:statement
CREATE TABLE pull_request_comment_refusals (
    repository_id bigint NOT NULL CHECK (repository_id > 0),
    number bigint NOT NULL CHECK (number > 0),
    body_hash text NOT NULL,
    refused_at text NOT NULL,
    PRIMARY KEY (repository_id, number, body_hash)
);
-- +billet:end

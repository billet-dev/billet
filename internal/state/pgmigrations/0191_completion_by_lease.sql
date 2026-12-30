-- migration 191: completion_by_lease, for PostgreSQL
--
-- The twin of migrations/0191_completion_by_lease.sql, whose prose holds the reasoning.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every PostgreSQL ledger that applied this migration
-- refuses to open.

-- +billet:statement
CREATE TABLE pending_completions_by_lease (
    tier text NOT NULL CHECK (length(trim(tier)) > 0),
    request_id bigint NOT NULL CHECK (request_id != 0),
    lease_id text NOT NULL CHECK (length(trim(lease_id)) > 0),
    run_id bigint NOT NULL DEFAULT 0 CHECK (run_id >= 0),
    result text NOT NULL,
    lease_epoch bigint NOT NULL DEFAULT 0 CHECK (lease_epoch >= 0),
    lease_node text NOT NULL DEFAULT '',
    outcome text NOT NULL DEFAULT '' CHECK (outcome IN ('','done','failed')),
    release_only bigint NOT NULL DEFAULT 0 CHECK (release_only IN (0,1)),
    message_id bigint NOT NULL DEFAULT 0 CHECK (message_id >= 0),
    retired bigint NOT NULL DEFAULT 0 CHECK (retired IN (0,1)),
    acknowledged bigint NOT NULL DEFAULT 0 CHECK (acknowledged IN (0,1)),
    job_id text NOT NULL DEFAULT '',
    job_owner text NOT NULL DEFAULT '',
    job_repository text NOT NULL DEFAULT '',
    job_workflow_ref text NOT NULL DEFAULT '',
    job_event text NOT NULL DEFAULT '',
    job_runner_assigned_at text NOT NULL DEFAULT '',
    job_finished_at text NOT NULL DEFAULT '',
    PRIMARY KEY (tier, request_id, lease_id)
);
-- +billet:end

-- +billet:statement
INSERT INTO pending_completions_by_lease
    (tier, request_id, lease_id, run_id, result, lease_epoch, lease_node, outcome,
     release_only, message_id, retired, acknowledged, job_id, job_owner, job_repository,
     job_workflow_ref, job_event, job_runner_assigned_at, job_finished_at)
    SELECT tier, request_id, lease_id, run_id, result, lease_epoch, lease_node, outcome,
     release_only, message_id, retired, acknowledged, job_id, job_owner, job_repository,
     job_workflow_ref, job_event, job_runner_assigned_at, job_finished_at
      FROM pending_completions
     WHERE lease_id != '' AND (release_only = 1 OR job_runner_assigned_at != '' OR job_finished_at != ''
        OR lower(result) != 'canceled');
-- +billet:end

-- +billet:statement
DROP TABLE pending_completions;
-- +billet:end

-- +billet:statement
ALTER TABLE pending_completions_by_lease RENAME TO pending_completions;
-- +billet:end

-- +billet:statement
CREATE INDEX pending_completions_lease_idx ON pending_completions(lease_id);
-- +billet:end

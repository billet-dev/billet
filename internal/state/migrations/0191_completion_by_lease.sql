-- migration 191: completion_by_lease
--
-- A completion is kept for the lease it ends, which its runner's name gives, so what settles one
-- settles no other. The request stays in the key, since it is what a node is told.
--
-- A completion that names no runner is not kept, so a row written for one is not copied: one with
-- no lease, and one with a lease but no name, which is a cancellation without the times a
-- completion that names its runner carries. One whose compute was already proved gone is, since its
-- lease still has to be released.
--
-- A result may be empty: a completion GitHub gave none for still has a lease to end.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE pending_completions_by_lease (
    tier TEXT NOT NULL CHECK (length(trim(tier)) > 0),
    request_id INTEGER NOT NULL CHECK (request_id != 0),
    lease_id TEXT NOT NULL CHECK (length(trim(lease_id)) > 0),
    run_id INTEGER NOT NULL DEFAULT 0 CHECK (run_id >= 0),
    result TEXT NOT NULL,
    lease_epoch INTEGER NOT NULL DEFAULT 0 CHECK (lease_epoch >= 0),
    lease_node TEXT NOT NULL DEFAULT '',
    outcome TEXT NOT NULL DEFAULT '' CHECK (outcome IN ('','done','failed')),
    release_only INTEGER NOT NULL DEFAULT 0 CHECK (release_only IN (0,1)),
    message_id INTEGER NOT NULL DEFAULT 0 CHECK (message_id >= 0),
    retired INTEGER NOT NULL DEFAULT 0 CHECK (retired IN (0,1)),
    acknowledged INTEGER NOT NULL DEFAULT 0 CHECK (acknowledged IN (0,1)),
    job_id TEXT NOT NULL DEFAULT '',
    job_owner TEXT NOT NULL DEFAULT '',
    job_repository TEXT NOT NULL DEFAULT '',
    job_workflow_ref TEXT NOT NULL DEFAULT '',
    job_event TEXT NOT NULL DEFAULT '',
    job_runner_assigned_at TEXT NOT NULL DEFAULT '',
    job_finished_at TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (tier, request_id, lease_id)
) STRICT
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
        OR lower(result) != 'canceled')
-- +billet:end

-- +billet:statement
DROP TABLE pending_completions
-- +billet:end

-- +billet:statement
ALTER TABLE pending_completions_by_lease RENAME TO pending_completions
-- +billet:end

-- +billet:statement
CREATE INDEX pending_completions_lease_idx ON pending_completions(lease_id)
-- +billet:end

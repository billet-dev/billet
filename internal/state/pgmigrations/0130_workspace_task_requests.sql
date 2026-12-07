-- migration 130: workspace_task_requests
--
-- The twin of internal/state/migrations/0130_workspace_task_requests.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE workspace_task_requests (
    id text PRIMARY KEY NOT NULL,
    workspace_id text NOT NULL,
    prompt text NOT NULL,
    permission_mode text NOT NULL,
    asked_by_client text NOT NULL,
    asked_by_token text NOT NULL,
    asked_at text NOT NULL,
    state text NOT NULL,
    start_request text NOT NULL DEFAULT '',
    decided_at text NOT NULL DEFAULT '',
    decided_by text NOT NULL DEFAULT '',
    detail text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_task_requests_open_idx ON workspace_task_requests(workspace_id)
    WHERE state IN ('waiting', 'delivering');
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_task_requests_workspace_idx ON workspace_task_requests(workspace_id, asked_at);
-- +billet:end

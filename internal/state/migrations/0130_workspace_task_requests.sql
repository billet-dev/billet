-- migration 130: workspace_task_requests
--
-- A TASK AN MCP CLIENT ASKED FOR A WORKSPACE'S AGENT, WAITING FOR ITS OWNER (#1623). A tool
-- call may be an agent's own, reading what someone else wrote, so nothing an MCP client asks
-- is asked of an agent until the workspace's owner confirms it outside MCP, as #1321's rule
-- holds a schedule in auto paused. A request is recorded with the words the client asked
-- (its prompt and permission mode), the name the client gave itself, which is its own claim,
-- and the edge token it asked with; it is never asked of an agent from here.
--
-- state is waiting (recorded, its owner not yet asked), delivering (its owner confirmed it on
-- a running workspace and its guest is being asked), delivered (its guest accepted it, under
-- start_request, or it rides its workspace's first launch, written into workspace_tasks in the
-- confirm's own transaction), discarded (its owner discarded it), refused (its owner confirmed
-- it and its guest or the plane refused it for good) or unknown (its guest was asked and
-- whether it accepted could not be told: never confirmable again, its owner asks anew). A
-- closed set in Go (workspace.TaskRequestState), not a CHECK, for the reason migration 35
-- gives. ONE OPEN A WORKSPACE, by the partial unique index: a second ask while one waits or is
-- delivered is refused, so the owner confirms the words they read and no other.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE workspace_task_requests (
    id TEXT PRIMARY KEY NOT NULL,
    workspace_id TEXT NOT NULL,
    prompt TEXT NOT NULL,
    permission_mode TEXT NOT NULL,
    asked_by_client TEXT NOT NULL,
    asked_by_token TEXT NOT NULL,
    asked_at TEXT NOT NULL,
    state TEXT NOT NULL,
    start_request TEXT NOT NULL DEFAULT '',
    decided_at TEXT NOT NULL DEFAULT '',
    decided_by TEXT NOT NULL DEFAULT '',
    detail TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX workspace_task_requests_open_idx ON workspace_task_requests(workspace_id)
    WHERE state IN ('waiting', 'delivering')
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_task_requests_workspace_idx ON workspace_task_requests(workspace_id, asked_at)
-- +billet:end

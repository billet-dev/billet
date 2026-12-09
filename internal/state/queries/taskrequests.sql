-- A task an MCP client asked for a workspace's agent, waiting for its owner (#1623, migration
-- 130). Its words are recorded and decided here; nothing here asks an agent anything.

-- name: InsertWorkspaceTaskRequest :exec
INSERT INTO workspace_task_requests (id, workspace_id, prompt, permission_mode, asked_by_client,
                                     asked_by_token, asked_at, state)
VALUES (@id, @workspace_id, @prompt, @permission_mode, @asked_by_client, @asked_by_token, @asked_at,
        'waiting');

-- name: ReadOpenWorkspaceTaskRequest :one
-- A workspace's one task waiting for its owner or being delivered, if any.
SELECT id, workspace_id, prompt, permission_mode, asked_by_client, asked_by_token, asked_at, state,
       start_request, decided_at, decided_by, detail, decided_by_client, decided_own_hand
  FROM workspace_task_requests
 WHERE workspace_id = @workspace_id AND state IN ('waiting', 'delivering');

-- name: ReadWorkspaceTaskRequest :one
SELECT id, workspace_id, prompt, permission_mode, asked_by_client, asked_by_token, asked_at, state,
       start_request, decided_at, decided_by, detail, decided_by_client, decided_own_hand
  FROM workspace_task_requests WHERE id = @id;

-- name: DecideWorkspaceTaskRequest :execrows
-- Move a request from the state it was read in, and only from it, recording who decided it and
-- through which grant (#1656), when, the start its guest accepted it under, and why.
UPDATE workspace_task_requests
   SET state = @state, start_request = @start_request, decided_at = @decided_at,
       decided_by = @decided_by, decided_by_client = @decided_by_client,
       decided_own_hand = @decided_own_hand, detail = @detail
 WHERE id = @id AND state = @from_state;

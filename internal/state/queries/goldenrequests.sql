-- Golden requests: a person's request for a repository's first golden, which an operator, or
-- the operator's pre-approval, approves by building it (migration 133, #1588).

-- name: InsertGoldenRequest :exec
INSERT INTO golden_requests
   (id, repository_id, scope, organisation_id, requested_by_id, requested_by, note, state, requested_at)
VALUES (@id, @repository_id, @scope, @organisation_id, @requested_by_id, @requested_by, @note, 'requested',
        @requested_at);

-- name: ReadGoldenRequest :one
SELECT id, repository_id, scope, organisation_id, requested_by_id, requested_by, note, state, requested_at,
       image, vcpu, memory, network, golden_id, decided_by, decided_at, detail
  FROM golden_requests
 WHERE id = @id;

-- name: ReadOpenGoldenRequest :many
-- A repository's open request, requested or building: at most one, by the partial unique index.
SELECT id, repository_id, scope, organisation_id, requested_by_id, requested_by, note, state, requested_at,
       image, vcpu, memory, network, golden_id, decided_by, decided_at, detail
  FROM golden_requests
 WHERE repository_id = @repository_id AND state IN ('requested', 'building');

-- name: ReadLatestGoldenRequest :many
-- A repository's newest request, whatever its state.
SELECT id, repository_id, scope, organisation_id, requested_by_id, requested_by, note, state, requested_at,
       image, vcpu, memory, network, golden_id, decided_by, decided_at, detail
  FROM golden_requests
 WHERE repository_id = @repository_id
 ORDER BY requested_at DESC, id DESC
 LIMIT 1;

-- name: ListGoldenRequests :many
-- The open requests, or every one with include_closed, newest first, at most max_rows.
SELECT id, repository_id, scope, organisation_id, requested_by_id, requested_by, note, state, requested_at,
       image, vcpu, memory, network, golden_id, decided_by, decided_at, detail
  FROM golden_requests
 WHERE CAST(@include_closed AS BIGINT) = 1 OR state IN ('requested', 'building')
 ORDER BY requested_at DESC, id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListGoldenRequestsOfRequester :many
-- One person's requests, by GitHub's id, newest first, at most max_rows.
SELECT id, repository_id, scope, organisation_id, requested_by_id, requested_by, note, state, requested_at,
       image, vcpu, memory, network, golden_id, decided_by, decided_at, detail
  FROM golden_requests
 WHERE requested_by_id = @requested_by_id
 ORDER BY requested_at DESC, id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: CountGoldenRequestsOfRequesterSince :one
SELECT CAST(COUNT(*) AS BIGINT) FROM golden_requests
 WHERE requested_by_id = @requested_by_id AND requested_at >= @since;

-- name: CountGoldenRequestsOfRepositorySince :one
-- A repository's requests in a day, withdrawals left out: one writer's asks and cancels cannot
-- shut every other writer out, and their own count still holds them.
SELECT CAST(COUNT(*) AS BIGINT) FROM golden_requests
 WHERE repository_id = @repository_id AND requested_at >= @since AND state <> 'cancelled';

-- name: StartGoldenRequest :execrows
-- A request approved: its golden recorded in the same transaction, only from requested.
UPDATE golden_requests
   SET state = 'building', image = @image, vcpu = @vcpu, memory = @memory, network = @network,
       golden_id = @golden_id, decided_by = @decided_by, decided_at = @decided_at
 WHERE id = @id AND state = 'requested';

-- name: CloseGoldenRequest :execrows
-- A request moved from exactly the state it was read in to one that ends it; who decided it, and
-- when, are kept when its approval already said.
UPDATE golden_requests
   SET state = @to_state, decided_by = CASE WHEN decided_by = '' THEN @decided_by ELSE decided_by END,
       decided_at = CASE WHEN decided_by = '' THEN @decided_at ELSE decided_at END, detail = @detail
 WHERE id = @id AND state = @from_state;

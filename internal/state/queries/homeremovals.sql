-- A person's credential home removed (migration 153, #1465): a removal is recorded in the
-- transaction that admits it, open while the home is not proved gone, and kept once it
-- is as the removal's audit.

-- name: CountLiveWorkspacesOfHome :one
-- How many of an owner's workspaces in one organisation are neither destroyed nor failed:
-- each still holds, or may again hold, the home.
SELECT CAST(COUNT(*) AS BIGINT)
  FROM workspaces
 WHERE organisation_id = @org_id AND owner_id = @user_id AND state NOT IN ('destroyed', 'failed');

-- name: CountOwedComputeHomesOfOwner :one
-- How many compute keys to an owner's home are still owed their revocation.
SELECT CAST(COUNT(*) AS BIGINT)
  FROM workspace_compute_homes
 WHERE owner_org = @owner_org AND owner_user = @owner_user AND state = 'owed';

-- name: ReadOpenHomeRemoval :one
-- An owner's removal that is not yet proved done, if there is one.
SELECT id, org_id, user_id, backend, place, requested_by, requested_at, state, detail, finished_at
  FROM home_removals
 WHERE org_id = @org_id AND user_id = @user_id AND state = 'removing';

-- name: InsertHomeRemoval :exec
-- Records an admitted removal, open. The partial unique index refuses a second open one.
INSERT INTO home_removals (id, org_id, user_id, backend, place, requested_by, requested_at, state)
VALUES (@id, @org_id, @user_id, @backend, @place, @requested_by, @requested_at, 'removing');

-- name: FinishHomeRemoval :execrows
-- Records an open removal proved done. Only an open row moves.
UPDATE home_removals
   SET state = 'removed', detail = @detail, finished_at = @finished_at
 WHERE id = @id AND state = 'removing';

-- name: AbandonHomeRemoval :execrows
-- Records an open removal an operator gave up, saying who and why. Only an open row moves.
UPDATE home_removals
   SET state = 'abandoned', detail = @detail, finished_at = @finished_at
 WHERE id = @id AND state = 'removing';

-- name: NoteHomeRemoval :execrows
-- Records what an open removal's last attempt could not tell, leaving it open.
UPDATE home_removals
   SET detail = @detail
 WHERE id = @id AND state = 'removing';

-- name: ListHomeRemovalsOfOwner :many
-- An owner's removals, newest first.
SELECT id, org_id, user_id, backend, place, requested_by, requested_at, state, detail, finished_at
  FROM home_removals
 WHERE org_id = @org_id AND user_id = @user_id
 ORDER BY requested_at DESC, id DESC
 LIMIT CAST(@row_limit AS BIGINT);

-- name: ListOpenHomeRemovals :many
-- Every removal on a backend not yet proved done, oldest first: what the controller carries out.
SELECT id, org_id, user_id, backend, place, requested_by, requested_at, state, detail, finished_at
  FROM home_removals
 WHERE backend = @backend AND state = 'removing'
 ORDER BY requested_at, id
 LIMIT CAST(@row_limit AS BIGINT);

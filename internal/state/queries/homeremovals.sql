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
SELECT id, org_id, user_id, backend, place, requested_by, requested_at, state, detail, finished_at, target, phase,
       attempted_until
  FROM home_removals
 WHERE org_id = @org_id AND user_id = @user_id AND state = 'removing';

-- name: InsertHomeRemoval :exec
-- Records an admitted removal, open, bound to its target (migration 167). The partial unique index
-- refuses a second open one.
INSERT INTO home_removals (id, org_id, user_id, backend, place, requested_by, requested_at, state, target)
VALUES (@id, @org_id, @user_id, @backend, @place, @requested_by, @requested_at, 'removing', @target);

-- name: FinishHomeRemoval :execrows
-- Records an open removal proved done. Only an open row moves.
UPDATE home_removals
   SET state = 'removed', detail = @detail, finished_at = @finished_at
 WHERE id = @id AND state = 'removing';

-- name: AbandonHomeRemoval :execrows
-- Records an open removal an operator gave up, saying who and why, in any phase, and only once
-- nothing of it may still be running: no node's emptying and no delete of its access point
-- (migration 167). Only an open row moves.
UPDATE home_removals
   SET state = 'abandoned', detail = @detail, finished_at = @finished_at
 WHERE id = @id AND state = 'removing' AND attempted_until <= @finished_at;

-- name: NoteHomeRemoval :execrows
-- Records what an open removal's last attempt could not tell, leaving it open.
UPDATE home_removals
   SET detail = @detail
 WHERE id = @id AND state = 'removing';

-- name: ListHomeRemovalsOfOwner :many
-- An owner's removals, newest first.
SELECT id, org_id, user_id, backend, place, requested_by, requested_at, state, detail, finished_at, target, phase,
       attempted_until
  FROM home_removals
 WHERE org_id = @org_id AND user_id = @user_id
 ORDER BY requested_at DESC, id DESC
 LIMIT CAST(@row_limit AS BIGINT);

-- name: ListOpenHomeRemovals :many
-- Every removal on a backend not yet proved done, least recently attempted first, then oldest:
-- what the controller carries out.
SELECT id, org_id, user_id, backend, place, requested_by, requested_at, state, detail, finished_at, target, phase,
       attempted_until
  FROM home_removals
 WHERE backend = @backend AND state = 'removing'
 ORDER BY attempted_until, requested_at, id
 LIMIT CAST(@row_limit AS BIGINT);

-- name: AttemptHomeRemoval :execrows
-- Records that an open removal at phase is about to be dispatched, and may run until until. Only an
-- open row at that phase, bound to that target, moves.
UPDATE home_removals
   SET attempted_until = CASE WHEN attempted_until > @attempted_until THEN attempted_until ELSE @attempted_until END
 WHERE id = @id AND state = 'removing' AND phase = @phase AND target = @target;

-- name: MarkHomeRemovalEmptied :execrows
-- Records that a node read an open removal's home back holding nothing, through its target. Only an
-- open, admitted row bound to that target moves.
UPDATE home_removals
   SET phase = 'emptied', detail = @detail
 WHERE id = @id AND state = 'removing' AND phase = 'admitted' AND target = @target;

-- name: ClaimHomeRemovalDeleting :execrows
-- Records that an emptied removal's target is about to be deleted, and that the delete may run until
-- until, which an abandonment waits out; asked again before every delete, so one abandoned since is
-- never sent another. Only an open row emptied or already deleting, bound to that target, moves.
UPDATE home_removals
   SET phase = 'deleting',
       attempted_until = CASE WHEN attempted_until > @attempted_until THEN attempted_until ELSE @attempted_until END
 WHERE id = @id AND state = 'removing' AND phase IN ('emptied', 'deleting') AND target = @target;

-- name: HoldRestoredHomeRemovals :execrows
-- Abandons every open removal of a ledger a restore put back, in every phase (#1465): the one write a
-- restore makes to the ledger it restores, since each may have been ended since in the ledger it
-- replaced. Only the columns migration 153 made, so a restored ledger of any schema since takes it.
UPDATE home_removals
   SET state = 'abandoned', detail = @detail, finished_at = @finished_at
 WHERE state = 'removing';

-- name: CountOpenHomeRemovals :one
-- How many removals are open, on any backend: what a restore's hold reads back as none.
SELECT CAST(COUNT(*) AS BIGINT) FROM home_removals WHERE state = 'removing';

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
       attempted_until, authority, revoking_at, revoke_until
  FROM home_removals
 WHERE org_id = @org_id AND user_id = @user_id AND state = 'removing';

-- name: ReadHomeRemoval :one
-- One removal by its id, open or finished.
SELECT id, org_id, user_id, backend, place, requested_by, requested_at, state, detail, finished_at, target, phase,
       attempted_until, authority, revoking_at, revoke_until
  FROM home_removals
 WHERE id = @id;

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
-- Records an open removal an operator gave up, saying who and why, in any phase, and only once its
-- abandonment was reserved no later than drained_before and nothing of it may still be running: no
-- node's emptying, no delete of its access point and no tag of it (migration 167). Only an open row
-- moves.
UPDATE home_removals
   SET state = 'abandoned', detail = @detail, finished_at = @finished_at
 WHERE id = @id AND state = 'removing' AND revoking_at <> '' AND revoking_at <= @drained_before
   AND attempted_until <= @finished_at;

-- name: ReserveHomeRemovalAbandon :execrows
-- Reserves an open removal's abandonment (migration 167), first at now and never moved after, and
-- takes the one abandon's turn at its tag until revoke_until: from now no dispatch, delete or tag of
-- it is claimed. Only an open row no other abandon holds the turn of moves.
UPDATE home_removals
   SET revoking_at = CASE WHEN revoking_at = '' THEN @now ELSE revoking_at END,
       revoke_until = @revoke_until
 WHERE id = @id AND state = 'removing' AND revoke_until <= @now;

-- name: CountRevokingHomeRemovalsOfOwner :one
-- How many of an owner's removals an abandon may still be taking a tag off, until after now: a new
-- removal of theirs waits, so that abandon never takes its tag off (migration 167).
SELECT CAST(COUNT(*) AS BIGINT)
  FROM home_removals
 WHERE org_id = @org_id AND user_id = @user_id AND revoke_until > @now;

-- name: AuthorizeHomeRemoval :execrows
-- Records that its operator is about to tag an open removal's target with authority, the tag's call
-- running until until; reset, its authority had lapsed, and it begins again at admitted under a new
-- authority, so no emptying proved under a lapsed one is acted on. Only an open row bound to that
-- target, not reserved for its abandonment, moves.
UPDATE home_removals
   SET attempted_until = CASE WHEN attempted_until > @attempted_until THEN attempted_until ELSE @attempted_until END,
       phase = CASE WHEN CAST(@reset AS BIGINT) = 1 THEN 'admitted' ELSE phase END,
       authority = @authority
 WHERE id = @id AND state = 'removing' AND revoking_at = '' AND target = @target;

-- name: NoteHomeRemoval :execrows
-- Records what an open removal's last attempt could not tell, leaving it open.
UPDATE home_removals
   SET detail = @detail
 WHERE id = @id AND state = 'removing';

-- name: ListHomeRemovalsOfOwner :many
-- An owner's removals, newest first.
SELECT id, org_id, user_id, backend, place, requested_by, requested_at, state, detail, finished_at, target, phase,
       attempted_until, authority, revoking_at, revoke_until
  FROM home_removals
 WHERE org_id = @org_id AND user_id = @user_id
 ORDER BY requested_at DESC, id DESC
 LIMIT CAST(@row_limit AS BIGINT);

-- name: ListOpenHomeRemovals :many
-- Every removal on a backend not yet proved done, least recently attempted first, then oldest:
-- what the controller carries out.
SELECT id, org_id, user_id, backend, place, requested_by, requested_at, state, detail, finished_at, target, phase,
       attempted_until, authority, revoking_at, revoke_until
  FROM home_removals
 WHERE backend = @backend AND state = 'removing'
 ORDER BY attempted_until, requested_at, id
 LIMIT CAST(@row_limit AS BIGINT);

-- name: AttemptHomeRemoval :execrows
-- Records that an open removal at phase is about to be dispatched, and may run until until. Only an
-- open row at that phase, bound to that target, moves.
UPDATE home_removals
   SET attempted_until = CASE WHEN attempted_until > @attempted_until THEN attempted_until ELSE @attempted_until END
 WHERE id = @id AND state = 'removing' AND revoking_at = '' AND phase = @phase AND target = @target;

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
 WHERE id = @id AND state = 'removing' AND revoking_at = '' AND phase IN ('emptied', 'deleting')
   AND target = @target;

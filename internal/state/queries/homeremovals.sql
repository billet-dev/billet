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
       attempted_until, run, generation, guarded
  FROM home_removals
 WHERE org_id = @org_id AND user_id = @user_id AND state = 'removing';

-- name: ReadHomeRemoval :one
-- One removal by its id, open or finished.
SELECT id, org_id, user_id, backend, place, requested_by, requested_at, state, detail, finished_at, target, phase,
       attempted_until, run, generation, guarded
  FROM home_removals
 WHERE id = @id;

-- name: InsertHomeRemoval :exec
-- Records an admitted removal, open, bound to its target (migration 167) and, for a CephFS home, to its
-- generation and guard as they were read (migration 175). The partial unique index refuses a second open one.
INSERT INTO home_removals (id, org_id, user_id, backend, place, requested_by, requested_at, state, target,
                           generation, guarded)
VALUES (@id, @org_id, @user_id, @backend, @place, @requested_by, @requested_at, 'removing', @target,
        @generation, @guarded);

-- name: FinishHomeRemoval :execrows
-- Records an open removal proved done. Only an open row no run has claimed moves (#2274): one a run holds, or
-- held, is finished by its run alone (FinishHomeRemovalOfRun), so this never ends a hold a run still keeps. Nor
-- one bound to a target (#2278): an access point or an incarnation recorded removed is never bound again, so it is
-- recorded removed only by the run that proved it gone.
UPDATE home_removals
   SET state = 'removed', detail = @detail, finished_at = @finished_at
 WHERE id = @id AND state = 'removing' AND run = '' AND attempted_until = '' AND target = '';

-- name: AbandonHomeRemoval :execrows
-- Records an open removal an operator gave up, saying who and why, in any phase, and only once no step
-- of a run of it may still be running: no node's emptying, no delete of its access point and no tag of
-- it (migration 167). Only an open row moves.
-- A CephFS removal is abandoned here only while no run has claimed it (#2274); one a run holds, or held, is
-- abandoned by an abandon's own claim (AbandonHomeRemovalHeld), which waits a step out first.
UPDATE home_removals
   SET state = 'abandoned', detail = @detail, finished_at = @finished_at
 WHERE id = @id AND state = 'removing' AND attempted_until <= @finished_at AND (backend = 'efs' OR run = '');

-- name: AbandonHomeRemovalHeld :execrows
-- Records an open EFS removal an operator gave up, only while the abandon still holds it: its own claim,
-- run and window as it recorded them, not yet passed. A ledger restored from before the abandon claimed
-- it, or a claim of the abandon's that passed, abandons nothing (migration 167).
UPDATE home_removals
   SET state = 'abandoned', detail = @detail, finished_at = @finished_at
 WHERE id = @id AND state = 'removing' AND run = @run AND run <> '' AND attempted_until = @attempted_until
   AND attempted_until > @finished_at;

-- name: ClaimHomeRemovalRun :execrows
-- Claims a run of an open removal for run, its first step running until until: only once no step of
-- another run may still be running, so two runs never overlap (migration 167). Only an open row bound to
-- that target moves.
UPDATE home_removals
   SET attempted_until = @attempted_until, run = @run
 WHERE id = @id AND state = 'removing' AND target = @target AND attempted_until <= @now;

-- name: NoteHomeRemovalOfRun :execrows
-- Records what run said of an open removal, only while run holds it.
UPDATE home_removals
   SET detail = @detail
 WHERE id = @id AND state = 'removing' AND run = @run AND run <> '';

-- name: FinishHomeRemovalOfRun :execrows
-- Records an open removal proved done by run, only while run holds it, its delete claimed through its
-- own target.
UPDATE home_removals
   SET state = 'removed', detail = @detail, finished_at = @finished_at
 WHERE id = @id AND state = 'removing' AND run = @run AND run <> '' AND phase = 'deleting' AND target = @target;

-- name: NoteHomeRemoval :execrows
-- Records what an open removal's last attempt could not tell, leaving it open. Only an open row no run has
-- claimed moves (#2274); a run notes its own (NoteHomeRemovalOfRun).
UPDATE home_removals
   SET detail = @detail
 WHERE id = @id AND state = 'removing' AND run = '' AND attempted_until = '';

-- name: ListHomeRemovalsOfOwner :many
-- An owner's removals, newest first.
SELECT id, org_id, user_id, backend, place, requested_by, requested_at, state, detail, finished_at, target, phase,
       attempted_until, run, generation, guarded
  FROM home_removals
 WHERE org_id = @org_id AND user_id = @user_id
 ORDER BY requested_at DESC, id DESC
 LIMIT CAST(@row_limit AS BIGINT);

-- name: AttemptHomeRemoval :execrows
-- Records that run is about to dispatch a step of an open removal at phase to a node, which may run
-- until until. Only an open row at that phase, bound to that target, that run holds with its window not
-- yet passed, moves: a run that lost its claim sends nothing more.
UPDATE home_removals
   SET attempted_until = CASE WHEN attempted_until > @attempted_until THEN attempted_until ELSE @attempted_until END
 WHERE id = @id AND state = 'removing' AND backend = 'efs' AND phase = @phase AND target = @target AND target <> ''
   AND run = @run AND run <> '' AND attempted_until > @now;

-- name: MarkHomeRemovalEmptied :execrows
-- Records that a node read an open removal's home back holding nothing, through its target, in run.
-- Only an open, admitted EFS row bound to that target, an access point, that run holds moves: a CephFS
-- removal is never emptied, its subvolume removed whole (#2274).
UPDATE home_removals
   SET phase = 'emptied', detail = @detail
 WHERE id = @id AND state = 'removing' AND backend = 'efs' AND phase = 'admitted' AND target = @target
   AND target <> '' AND run = @run AND run <> '';

-- name: ClaimHomeRemovalDeleting :execrows
-- Records that run is about to delete an emptied removal's target, and that the delete may run until
-- until, which an abandonment waits out; asked again before every delete, so one abandoned since is
-- never sent another. Only an open row emptied or already deleting, bound to that target, that run holds
-- with its window not yet passed, moves.
UPDATE home_removals
   SET phase = 'deleting',
       attempted_until = CASE WHEN attempted_until > @attempted_until THEN attempted_until ELSE @attempted_until END
 WHERE id = @id AND state = 'removing' AND backend = 'efs' AND phase IN ('emptied', 'deleting') AND target = @target
   AND target <> '' AND run = @run AND run <> '' AND attempted_until > @now;

-- name: ListOpenHomeRemovals :many
-- Every removal not yet proved done, oldest first, at most row_limit: what an operator reads to see the
-- removals owners asked for and ones left open.
SELECT id, org_id, user_id, backend, place, requested_by, requested_at, state, detail, finished_at, target, phase,
       attempted_until, run, generation, guarded
  FROM home_removals
 WHERE state = 'removing'
 ORDER BY requested_at, id
 LIMIT CAST(@row_limit AS BIGINT);

-- name: InsertHomeRemovalEvent :exec
-- Records one move of a removal in its trail (migration 168), in the transaction of the move.
INSERT INTO home_removal_events (id, seq, at, removal_id, org_id, user_id, kind, actor_kind, actor_id, actor,
                                 detail)
VALUES (@id, (SELECT COALESCE(MAX(seq), 0) + 1 FROM home_removal_events), @at, @removal_id, @org_id, @user_id, @kind,
        @actor_kind, @actor_id, @actor, @detail);

-- name: ListHomeRemovalEvents :many
-- The trail of every owner's removals, newest first, at most row_limit.
SELECT id, seq, at, removal_id, org_id, user_id, kind, actor_kind, actor_id, actor, detail
  FROM home_removal_events
 ORDER BY seq DESC
 LIMIT CAST(@row_limit AS BIGINT);

-- name: ListHomeRemovalEventsOfOwner :many
-- The trail of one owner's removals, newest first, at most row_limit.
SELECT id, seq, at, removal_id, org_id, user_id, kind, actor_kind, actor_id, actor, detail
  FROM home_removal_events
 WHERE org_id = @org_id AND user_id = @user_id
 ORDER BY seq DESC
 LIMIT CAST(@row_limit AS BIGINT);

-- name: CountHomeEvidenceOfOwner :one
-- What says billet gave an owner a home in one organisation: their workspaces there, in any state, and an
-- EFS uid given them, together.
SELECT CAST((SELECT COUNT(*) FROM workspaces w WHERE w.organisation_id = @org_id AND w.owner_id = @user_id)
          + (SELECT COUNT(*) FROM efs_home_owners e WHERE e.org_id = @org_id AND e.user_id = @user_id)
       AS BIGINT);

-- name: CountRemovedHomeRemovalsOfTarget :one
-- How many of an owner's removals were carried out through one access point (#1465): a removal carried
-- out deleted it, so no removal is bound to it again.
SELECT CAST(COUNT(*) AS BIGINT)
  FROM home_removals
 WHERE org_id = @org_id AND user_id = @user_id AND state = 'removed' AND target = @target;

-- name: ClaimCephFSHomeRemovalDeleting :execrows
-- Records that run is about to ask the cluster to remove an open CephFS removal's subvolume, and that the
-- removal may run until until, which another run and an abandonment wait out (#2274); asked before every
-- removal, so one abandoned or overtaken since is never asked again. Only an open CephFS row, admitted or
-- already deleting, bound to that incarnation (#2278), that run holds with its window not yet passed, moves.
UPDATE home_removals
   SET phase = 'deleting',
       attempted_until = CASE WHEN attempted_until > @attempted_until THEN attempted_until ELSE @attempted_until END
 WHERE id = @id AND state = 'removing' AND backend = 'cephfs' AND phase IN ('admitted', 'deleting')
   AND target = @target AND run = @run AND run <> '' AND attempted_until > @now;

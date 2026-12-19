-- name: ReadIdleStop :one
-- A browser deployment's idle stop under way (#2256), if one is recorded: what the stop did, so
-- what follows it undoes exactly that. sql.ErrNoRows is none.
SELECT phase, node, cordoned_at, schedule, schedule_group, wake_at, instance, boot_id, controller_epoch, began_at
  FROM idle_stop WHERE id = 1;

-- name: InsertIdleStop :exec
-- Record an idle stop before it touches anything (#2256), in the transaction that takes its
-- cordon. One row: a second stop while one is recorded fails on the key.
INSERT INTO idle_stop (id, phase, node, cordoned_at, schedule, schedule_group, wake_at, instance, boot_id,
                       controller_epoch, began_at)
VALUES (1, 'cordoned', @node, @cordoned_at, @schedule, @schedule_group, @wake_at, @instance, @boot_id,
        @controller_epoch, @began_at);

-- name: AdvanceIdleStop :execrows
-- Move the idle stop begun at @began_at from @from_phase to @to_phase. Zero rows is a stop
-- that is not that one, or not in that phase: another's, or one already undone.
UPDATE idle_stop SET phase = @to_phase
 WHERE id = 1 AND began_at = @began_at AND phase = @from_phase;

-- name: DeleteIdleStop :execrows
-- Forget the idle stop begun at @began_at, once what it did is undone. Zero rows is another
-- stop's record, or none.
DELETE FROM idle_stop WHERE id = 1 AND began_at = @began_at;

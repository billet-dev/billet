-- name: InsertIdleMissed :execrows
-- Record what a host that stops when idle missed (#2256), once: zero rows is one already recorded.
INSERT INTO idle_missed (kind, ref, missed, due_at, error_code, found_at)
VALUES (@kind, @ref, @missed, @due_at, @error_code, @found_at)
ON CONFLICT (kind, ref) DO NOTHING;

-- name: ListIdleMissed :many
-- What was missed and found since @since, the newest first.
SELECT kind, ref, missed, due_at, error_code, found_at
  FROM idle_missed WHERE found_at >= @since
 ORDER BY found_at DESC, kind, ref;

-- name: PruneIdleMissed :exec
-- Forget what was found before @before.
DELETE FROM idle_missed WHERE found_at < @before;

-- name: ReadIdleMissedReads :one
-- How far slots have been counted, and how the dead-letter queue's last reads went. sql.ErrNoRows is
-- a deployment that has done neither.
SELECT slots_through, held_room, queue_read_at, queue_failed_at FROM idle_missed_reads WHERE id = 1;

-- name: WriteIdleSlotsThrough :exec
-- Keep-alive slots due up to @slots_through are accounted for. Only ever forward, whatever the
-- clock does, so a slot counted once is never counted again; and none is held for a stop any more.
INSERT INTO idle_missed_reads (id, slots_through) VALUES (1, @slots_through)
ON CONFLICT (id) DO UPDATE SET slots_through = CASE
	WHEN excluded.slots_through > idle_missed_reads.slots_through THEN excluded.slots_through
	ELSE idle_missed_reads.slots_through END, held_room = '';

-- name: HoldIdleSlots :exec
-- The slots waiting at or before slots_through are held by the deployment's cap until @room, for a stop
-- that is beginning.
UPDATE idle_missed_reads SET held_room = @room WHERE id = 1;

-- name: WriteIdleQueueRead :exec
-- The dead-letter queue was read to its end at @at, which forgets a read that failed before.
INSERT INTO idle_missed_reads (id, queue_read_at) VALUES (1, @at)
ON CONFLICT (id) DO UPDATE SET queue_read_at = excluded.queue_read_at, queue_failed_at = '';

-- name: WriteIdleQueueFailed :exec
-- The dead-letter queue could not be read at @at.
INSERT INTO idle_missed_reads (id, queue_failed_at) VALUES (1, @at)
ON CONFLICT (id) DO UPDATE SET queue_failed_at = excluded.queue_failed_at;

-- name: ListWaitingKeepAliveSlots :many
-- The keep-alive slots due after @after and at or before @upto that have not fired, and when room or a
-- quota first refused each, empty for one nothing tried: a paused keep-alive's is due nothing.
SELECT next_at AS slot, CAST(CASE WHEN refused_slot = next_at THEN refused_at ELSE '' END AS TEXT) AS refused_at
  FROM browser_keepalive_schedules
 WHERE paused_reason = '' AND next_at > @after AND next_at <= @upto
 ORDER BY next_at;

-- name: ListHeldKeepAliveSlotsFired :many
-- The keep-alive slots due at or before @through that fired, or were skipped, at @since or later.
SELECT slot, created_at
  FROM browser_keepalive_runs
 WHERE slot <= @through AND created_at >= @since
 ORDER BY slot;

-- name: ListFiredKeepAliveSlots :many
-- The keep-alive slots due after @after and at or before @upto that fired, or were skipped, and when.
SELECT slot, created_at
  FROM browser_keepalive_runs
 WHERE slot > @after AND slot <= @upto
 ORDER BY slot;

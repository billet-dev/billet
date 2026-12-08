-- Golden rebuilds: one row a repository, by GitHub's id, and the one place a rebuild of its
-- golden on a change to its default branch is decided (migration 132, #1588).

-- name: ReadGoldenRebuild :one
SELECT repository_id, scope, head, head_etag, head_seen_at, poll_detail, queued_commit, queued_reason,
       queued_at, queued_against, building_golden, replaces, started_at, last_golden, last_outcome, last_detail, last_at,
       failed_head
  FROM golden_rebuilds
 WHERE repository_id = @repository_id;

-- name: ListGoldenRebuilds :many
SELECT repository_id, scope, head, head_etag, head_seen_at, poll_detail, queued_commit, queued_reason,
       queued_at, queued_against, building_golden, replaces, started_at, last_golden, last_outcome, last_detail, last_at,
       failed_head
  FROM golden_rebuilds
 ORDER BY scope, repository_id;

-- name: EnsureGoldenRebuild :exec
-- A repository's row, made the first time it is watched; its scope is the name it was last
-- watched by.
INSERT INTO golden_rebuilds (repository_id, scope) VALUES (@repository_id, @scope)
ON CONFLICT (repository_id) DO UPDATE SET scope = excluded.scope;

-- name: RecordGoldenRebuildPoll :execrows
-- What a poll read of the default branch, or why it could not tell.
UPDATE golden_rebuilds
   SET head = @head, head_etag = @head_etag, head_seen_at = @head_seen_at, poll_detail = @poll_detail
 WHERE repository_id = @repository_id;

-- name: QueueGoldenRebuild :execrows
-- A rebuild owed at a head against the repository's newest golden, a newer one overwriting an
-- older; none while one builds, whose golden is the newest that decides it once published; a
-- change never at the head whose last rebuild failed or was refused, which only a newer head
-- asks again, and a cadence whatever the head.
UPDATE golden_rebuilds
   SET queued_commit = @queued_commit, queued_reason = @queued_reason, queued_at = @queued_at,
       queued_against = @queued_against
 WHERE repository_id = @repository_id AND building_golden = '' AND @queued_against <> ''
   AND (failed_head <> @queued_commit OR @queued_reason = 'cadence');

-- name: StartGoldenRebuild :execrows
-- The owed rebuild asked: only the one owed at that head, and only while none builds, in the
-- transaction that records its golden.
UPDATE golden_rebuilds
   SET building_golden = @building_golden, replaces = @replaces, started_at = @started_at,
       queued_commit = '', queued_reason = '', queued_at = '', queued_against = ''
 WHERE repository_id = @repository_id AND building_golden = '' AND queued_commit = @queued_commit
   AND @queued_commit <> '';

-- name: DropGoldenRebuild :execrows
-- An owed rebuild decided against a golden no longer the newest, forgotten without an outcome,
-- so the next poll decides again against the newest: only the one owed at that head.
UPDATE golden_rebuilds
   SET queued_commit = '', queued_reason = '', queued_at = '', queued_against = ''
 WHERE repository_id = @repository_id AND building_golden = '' AND queued_commit = @queued_commit
   AND @queued_commit <> '';

-- name: CountBuildingGoldenRebuilds :one
SELECT CAST(COUNT(*) AS BIGINT) FROM golden_rebuilds WHERE building_golden <> '';

-- name: SettleGoldenRebuild :execrows
-- What became of the rebuild building: only that one, once.
UPDATE golden_rebuilds
   SET building_golden = '', last_golden = @building_golden, last_outcome = @last_outcome,
       last_detail = @last_detail, last_at = @last_at, failed_head = @failed_head
 WHERE repository_id = @repository_id AND building_golden = @building_golden AND @building_golden <> '';

-- name: RefuseGoldenRebuild :execrows
-- An owed rebuild that was never asked, its head not asked again: only the one owed at that
-- head, and only while none builds.
UPDATE golden_rebuilds
   SET queued_commit = '', queued_reason = '', queued_at = '', queued_against = '', last_golden = '',
       last_outcome = 'refused',
       last_detail = @last_detail, last_at = @last_at, failed_head = @queued_commit
 WHERE repository_id = @repository_id AND building_golden = '' AND queued_commit = @queued_commit
   AND @queued_commit <> '';

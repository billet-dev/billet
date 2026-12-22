-- A pull request's comment of its own jobs (#519): what the repository-id sweep read of
-- each run's pull requests, and billet's one comment on each pull request.

-- name: RecordRunPullRequestRead :exec
-- A run whose record's pull requests were read, by its proved repository id: written in the
-- same transaction as its pull requests, so a run with a read and no pull request listed
-- none, and one with no read was never read. A read again replaces its time.
INSERT INTO run_pull_request_reads (repository_id, run_id, read_at)
VALUES (CAST(@repository_id AS BIGINT), CAST(@run_id AS BIGINT), CAST(@read_at AS TEXT))
ON CONFLICT (repository_id, run_id) DO UPDATE SET read_at = excluded.read_at;

-- name: ClearRunPullRequests :exec
-- What one run's last read listed, cleared before a read whole records what it lists now, in
-- the same transaction: a pull request the run no longer lists is no longer its.
DELETE FROM run_pull_requests
 WHERE repository_id = CAST(@repository_id AS BIGINT) AND run_id = CAST(@run_id AS BIGINT);

-- name: RecordRunPullRequests :exec
-- The pull requests one run's record listed, up to 64 in one statement, packed by
-- internal/alloc packRunPullRequests as fixed-width records of 38 characters (the number
-- and the base repository's id, each 19 zero-padded digits), cut off the front one at a
-- step (RecordJobDestinations says why).
WITH RECURSIVE slot (n, rec, rest) AS (
    SELECT 0, substr(CAST(@packed AS TEXT), 1, 38),
           substr(CAST(@packed AS TEXT), 39)
     WHERE 0 < CAST(@row_count AS BIGINT)
    UNION ALL
    SELECT n + 1, substr(rest, 1, 38), substr(rest, 39)
      FROM slot WHERE n + 1 < CAST(@row_count AS BIGINT)
)
INSERT INTO run_pull_requests (repository_id, run_id, number, base_repository_id)
SELECT CAST(@repository_id AS BIGINT), CAST(@run_id AS BIGINT),
       CAST(substr(rec, 1, 19) AS BIGINT), CAST(substr(rec, 20, 19) AS BIGINT)
  FROM slot
 WHERE true
ON CONFLICT (repository_id, run_id, number, base_repository_id) DO NOTHING;

-- name: MarkRunPullRequestCommentsStale :exec
-- Every comment of a pull request one run's last read listed is looked at again, before a read
-- whole replaces what the run listed: one the run no longer lists may have no job left, and is
-- found by this alone.
UPDATE pull_request_comments
   SET stale_revision = stale_revision + 1
 WHERE EXISTS (SELECT 1 FROM run_pull_requests p
                WHERE p.repository_id = CAST(@repository_id AS BIGINT) AND p.run_id = CAST(@run_id AS BIGINT)
                  AND p.base_repository_id = p.repository_id
                  AND p.base_repository_id = pull_request_comments.repository_id
                  AND p.number = pull_request_comments.number);

-- name: ListPullRequestsDue :many
-- The pull requests whose comment may be due at @now, in the order of their next time (one never
-- looked at first), the newest job first among equals, at most @row_limit: those of their
-- repository's own runs (the run's repository is its base) with a job assigned at or after
-- @since, those whose comment is stale, and those with a create asked and not answered. A pull
-- request listed is only a candidate: its jobs' read holds each to its proved ids, and its comment
-- is written only where its body changed. One listed twice is kept once by the caller.
SELECT d.base_repository_id, d.number, d.next_at, d.newest
  FROM (SELECT p.base_repository_id AS base_repository_id, p.number AS number,
               CAST(COALESCE(c.next_at, '') AS TEXT) AS next_at, CAST(MAX(h.queued_at) AS TEXT) AS newest
          FROM run_pull_requests p
          JOIN job_history h ON h.github_run_id = p.run_id AND h.repository_id = p.repository_id
          LEFT JOIN pull_request_comments c ON c.repository_id = p.base_repository_id AND c.number = p.number
         WHERE p.repository_id = p.base_repository_id
           AND h.queued_at >= CAST(@since AS TEXT)
           AND (c.repository_id IS NULL OR c.next_at <= CAST(@now AS TEXT))
         GROUP BY p.base_repository_id, p.number, c.next_at
        UNION ALL
        SELECT c.repository_id, c.number, c.next_at, ''
          FROM pull_request_comments c
         WHERE (c.stale_revision > c.settled_revision OR c.create_asked_at != '')
           AND c.next_at <= CAST(@now AS TEXT)) d
 ORDER BY d.next_at ASC, d.newest DESC, d.base_repository_id, d.number
 LIMIT CAST(@row_limit AS BIGINT);

-- name: ListPullRequestJobs :many
-- The jobs of one pull request's runs assigned at or after @since: each job of a run whose
-- record listed the pull request with this base repository, recorded under that
-- repository's id. Its proved ids are spelled as alloc's provedIDs rule states them, and
-- a job is the pull request's own only where its proved repository id is the base's,
-- which the caller holds it to. recorded_target is the target its lease held: the history's,
-- recorded as the lease closed, or the live lease's, recorded before its runner registered;
-- empty where neither says.
SELECT h.lease_id, h.tier,
       CAST(COALESCE(NULLIF(h.github_target, ''), l.github_target, '') AS TEXT) AS recorded_target, h.workflow_ref, h.job_name, h.github_run_id, h.run_attempt,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id,
       h.result, COALESCE(h.conclusion, '') AS conclusion, h.disruption, h.queued_at,
       COALESCE(h.assigned_at, '') AS assigned_at, COALESCE(h.started_at, '') AS started_at,
       COALESCE(h.finished_at, '') AS finished_at, h.result_at, h.github_queued_at, h.github_started_at
  FROM job_history h
  LEFT JOIN leases l ON l.id = h.lease_id
 WHERE h.repository_id = CAST(@repository_id AS BIGINT)
   AND h.queued_at >= CAST(@since AS TEXT)
   AND h.github_run_id IN (
       SELECT p.run_id FROM run_pull_requests p
        WHERE p.repository_id = CAST(@repository_id AS BIGINT)
          AND p.base_repository_id = CAST(@repository_id AS BIGINT)
          AND p.number = CAST(@number AS BIGINT))
 ORDER BY h.lease_id;

-- name: ReadPullRequestComment :many
-- billet's comment on one pull request, as the ledger recorded it: none, or one row.
SELECT comment_id, body_hash, written_at, target_path, app_id, next_at, stale_revision, settled_revision,
       create_asked_at
  FROM pull_request_comments
 WHERE repository_id = CAST(@repository_id AS BIGINT) AND number = CAST(@number AS BIGINT);

-- name: CountPullRequestBodyRefusals :one
-- Whether GitHub refused this body for this pull request before: one, or none.
SELECT CAST(COUNT(*) AS BIGINT)
  FROM pull_request_comment_refusals
 WHERE repository_id = CAST(@repository_id AS BIGINT) AND number = CAST(@number AS BIGINT)
   AND body_hash = CAST(@body_hash AS TEXT);

-- name: RecordPullRequestCommentNext :exec
-- The soonest a pull request is looked at again, and, where @settle is 1, its comment settled up to
-- @seen, the stale revision the look read before it read the jobs: a later read of a run, which
-- raised it since, keeps the comment stale.
INSERT INTO pull_request_comments (repository_id, number, next_at)
VALUES (CAST(@repository_id AS BIGINT), CAST(@number AS BIGINT), CAST(@next_at AS TEXT))
ON CONFLICT (repository_id, number) DO UPDATE
   SET next_at = excluded.next_at,
       settled_revision = CASE WHEN CAST(@settle AS BIGINT) = 1 AND CAST(@seen AS BIGINT) > pull_request_comments.settled_revision
                               THEN CAST(@seen AS BIGINT) ELSE pull_request_comments.settled_revision END;

-- name: RecordPullRequestCommentCreateAsked :exec
-- billet is about to ask GitHub to create a pull request's comment through the App at @target_path
-- and @app_id: written, under the controller's fence, before the create is sent. A comment recorded
-- before, which was not found, is gone: its id and digest go with it.
INSERT INTO pull_request_comments (repository_id, number, create_asked_at, target_path, app_id)
VALUES (CAST(@repository_id AS BIGINT), CAST(@number AS BIGINT), CAST(@create_asked_at AS TEXT),
        CAST(@target_path AS TEXT), CAST(@app_id AS BIGINT))
ON CONFLICT (repository_id, number) DO UPDATE
   SET create_asked_at = excluded.create_asked_at, target_path = excluded.target_path, app_id = excluded.app_id,
       comment_id = 0, body_hash = '';

-- name: EnsurePullRequestComment :exec
-- A pull request's comment row, made before its jobs are first read, so a run's read racing the first
-- look raises a revision the look did not read.
INSERT INTO pull_request_comments (repository_id, number)
VALUES (CAST(@repository_id AS BIGINT), CAST(@number AS BIGINT))
ON CONFLICT (repository_id, number) DO NOTHING;

-- name: RecordPullRequestComment :exec
-- billet's comment on one pull request as GitHub holds it: its id, the digest of its body and when
-- that was written, the App that wrote it, the soonest it is looked at again, settled up to @seen,
-- and no create still asked.
INSERT INTO pull_request_comments (repository_id, number, comment_id, body_hash, written_at, target_path, app_id,
                                   next_at, settled_revision, create_asked_at)
VALUES (CAST(@repository_id AS BIGINT), CAST(@number AS BIGINT), CAST(@comment_id AS BIGINT),
        CAST(@body_hash AS TEXT), CAST(@written_at AS TEXT), CAST(@target_path AS TEXT), CAST(@app_id AS BIGINT),
        CAST(@next_at AS TEXT), CAST(@seen AS BIGINT), '')
ON CONFLICT (repository_id, number) DO UPDATE
   SET comment_id = excluded.comment_id, body_hash = excluded.body_hash, written_at = excluded.written_at,
       target_path = excluded.target_path, app_id = excluded.app_id, next_at = excluded.next_at,
       settled_revision = CASE WHEN excluded.settled_revision > pull_request_comments.settled_revision
                               THEN excluded.settled_revision ELSE pull_request_comments.settled_revision END,
       create_asked_at = '';

-- name: RecordPullRequestBodyRefused :exec
-- A body GitHub refused for one pull request, by its digest: none refused is sent again.
INSERT INTO pull_request_comment_refusals (repository_id, number, body_hash, refused_at)
VALUES (CAST(@repository_id AS BIGINT), CAST(@number AS BIGINT), CAST(@body_hash AS TEXT),
        CAST(@refused_at AS TEXT))
ON CONFLICT (repository_id, number, body_hash) DO NOTHING;

-- name: RecordPullRequestCommentFound :exec
-- billet's comment on one pull request found on GitHub, recorded with its App before it is edited: its
-- id alone, its digest left unknown so the next look reads GitHub again, its last write time and any
-- create asked kept until a write is confirmed.
UPDATE pull_request_comments
   SET comment_id = CAST(@comment_id AS BIGINT), body_hash = '', target_path = CAST(@target_path AS TEXT),
       app_id = CAST(@app_id AS BIGINT)
 WHERE repository_id = CAST(@repository_id AS BIGINT) AND number = CAST(@number AS BIGINT);

-- name: ForgetPullRequestComment :exec
-- billet's comment on one pull request is confirmed absent: its id, digest, write time, App and any
-- create asked go together, so nothing recorded stands for a comment GitHub does not hold.
UPDATE pull_request_comments
   SET comment_id = 0, body_hash = '', written_at = '', target_path = '', app_id = 0, create_asked_at = ''
 WHERE repository_id = CAST(@repository_id AS BIGINT) AND number = CAST(@number AS BIGINT);

-- name: ClearPullRequestCommentCreateAsked :exec
-- A create GitHub answered, refused or not, or retired, is no longer one to wait on; where no comment
-- of billet's stands, the App it was asked of is no longer bound to the pull request.
UPDATE pull_request_comments
   SET create_asked_at = '',
       target_path = CASE WHEN comment_id = 0 THEN '' ELSE target_path END,
       app_id = CASE WHEN comment_id = 0 THEN 0 ELSE app_id END
 WHERE repository_id = CAST(@repository_id AS BIGINT) AND number = CAST(@number AS BIGINT);

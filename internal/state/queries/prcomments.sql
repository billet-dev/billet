-- A pull request's comment of its own jobs (#519): what the repository-id sweep read of
-- each run's pull requests, and billet's one comment on each pull request.

-- name: RecordRunPullRequestRead :exec
-- A run whose record's pull requests were read, by its proved repository id: written in the
-- same transaction as its pull requests, so a run with a read and no pull request listed
-- none, and one with no read was never read. A read again replaces its time.
INSERT INTO run_pull_request_reads (repository_id, run_id, read_at)
VALUES (CAST(@repository_id AS BIGINT), CAST(@run_id AS BIGINT), CAST(@read_at AS TEXT))
ON CONFLICT (repository_id, run_id) DO UPDATE SET read_at = excluded.read_at;

-- name: RecordRunPullRequests :exec
-- The pull requests one run's record listed, up to 64 in one statement, packed by
-- internal/alloc packRunPullRequests as fixed-width records of 38 characters (the number
-- and the base repository's id, each 19 zero-padded digits), cut off the front one at a
-- step (RecordJobDestinations says why). A pull request recorded already is kept.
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
ON CONFLICT (repository_id, run_id, number) DO NOTHING;

-- name: ListPullRequestsWithJobs :many
-- The pull requests of a repository's own runs that a job was assigned for at or after
-- @since, the newest first, at most @row_limit: those whose comment may be due. A pull
-- request is listed only for a run of its base repository (the run's repository is its
-- base), and only by the job's recorded repository id, a superset its jobs' read narrows
-- by their proved ids.
SELECT p.base_repository_id, p.number, CAST(MAX(h.queued_at) AS TEXT) AS newest
  FROM run_pull_requests p
  JOIN job_history h ON h.github_run_id = p.run_id AND h.repository_id = p.repository_id
 WHERE p.repository_id = p.base_repository_id
   AND h.queued_at >= CAST(@since AS TEXT)
 GROUP BY p.base_repository_id, p.number
 ORDER BY newest DESC, p.base_repository_id, p.number
 LIMIT CAST(@row_limit AS BIGINT);

-- name: ListPullRequestJobs :many
-- The jobs of one pull request's runs assigned at or after @since: each job of a run whose
-- record listed the pull request with this base repository, recorded under that
-- repository's id. Its proved ids are spelled as alloc's provedIDs rule states them, and
-- a job is the pull request's own only where its proved repository id is the base's,
-- which the caller holds it to.
SELECT h.lease_id, h.tier, h.workflow_ref, h.job_name, h.github_run_id, h.run_attempt,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id,
       h.result, COALESCE(h.conclusion, '') AS conclusion, h.disruption, h.queued_at,
       COALESCE(h.assigned_at, '') AS assigned_at, COALESCE(h.started_at, '') AS started_at,
       COALESCE(h.finished_at, '') AS finished_at, h.result_at, h.github_queued_at
  FROM job_history h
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
SELECT comment_id, body_hash, written_at, refused_hash
  FROM pull_request_comments
 WHERE repository_id = CAST(@repository_id AS BIGINT) AND number = CAST(@number AS BIGINT);

-- name: RecordPullRequestComment :exec
-- billet's comment on one pull request as GitHub answered its write: the comment's id, the
-- digest of the body written and when.
INSERT INTO pull_request_comments (repository_id, number, comment_id, body_hash, written_at)
VALUES (CAST(@repository_id AS BIGINT), CAST(@number AS BIGINT), CAST(@comment_id AS BIGINT),
        CAST(@body_hash AS TEXT), CAST(@written_at AS TEXT))
ON CONFLICT (repository_id, number) DO UPDATE
   SET comment_id = excluded.comment_id, body_hash = excluded.body_hash, written_at = excluded.written_at;

-- name: RecordPullRequestCommentRefused :exec
-- A body GitHub refused for one pull request, by its digest, which is not sent again.
INSERT INTO pull_request_comments (repository_id, number, refused_hash)
VALUES (CAST(@repository_id AS BIGINT), CAST(@number AS BIGINT), CAST(@refused_hash AS TEXT))
ON CONFLICT (repository_id, number) DO UPDATE SET refused_hash = excluded.refused_hash;

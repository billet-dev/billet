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

-- name: ListPullRequestsDue :many
-- The pull requests whose comment may be due at @now: of their repository's own runs (the run's
-- repository is its base), with a job assigned at or after @since, whose jobs or runs changed
-- since their comment was last checked (a job's every recorded time, and its run's read), and
-- not before their next time; the newest first, at most @row_limit. A pull request listed is
-- only a candidate: its jobs' read holds each to its proved ids. Times compare as the ledger
-- writes them, nine fractional digits, so a change in the second it was checked compares after.
SELECT p.base_repository_id, p.number, CAST(MAX(h.queued_at) AS TEXT) AS newest
  FROM run_pull_requests p
  JOIN run_pull_request_reads r ON r.repository_id = p.repository_id AND r.run_id = p.run_id
  JOIN job_history h ON h.github_run_id = p.run_id AND h.repository_id = p.repository_id
  LEFT JOIN pull_request_comments c ON c.repository_id = p.base_repository_id AND c.number = p.number
 WHERE p.repository_id = p.base_repository_id
   AND h.queued_at >= CAST(@since AS TEXT)
   AND (c.repository_id IS NULL OR c.next_at <= CAST(@now AS TEXT))
 GROUP BY p.base_repository_id, p.number, c.checked_at
HAVING c.checked_at IS NULL
    OR MAX(h.queued_at) > c.checked_at
    OR MAX(COALESCE(h.assigned_at, '')) > c.checked_at
    OR MAX(COALESCE(h.started_at, '')) > c.checked_at
    OR MAX(COALESCE(h.finished_at, '')) > c.checked_at
    OR MAX(h.result_at) > c.checked_at
    OR MAX(h.github_queued_at) > c.checked_at
    OR MAX(r.read_at) > c.checked_at
 ORDER BY newest DESC, p.base_repository_id, p.number
 LIMIT CAST(@row_limit AS BIGINT);

-- name: ListPullRequestJobs :many
-- The jobs of one pull request's runs assigned at or after @since: each job of a run whose
-- record listed the pull request with this base repository, recorded under that
-- repository's id. Its proved ids are spelled as alloc's provedIDs rule states them, and
-- a job is the pull request's own only where its proved repository id is the base's,
-- which the caller holds it to. github_target is the target its lease held, empty while
-- it runs.
SELECT h.lease_id, h.tier, h.github_target, h.workflow_ref, h.job_name, h.github_run_id, h.run_attempt,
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
SELECT comment_id, body_hash, written_at, checked_at, next_at, create_asked_at
  FROM pull_request_comments
 WHERE repository_id = CAST(@repository_id AS BIGINT) AND number = CAST(@number AS BIGINT);

-- name: CountPullRequestBodyRefusals :one
-- Whether GitHub refused this body for this pull request before: one, or none.
SELECT CAST(COUNT(*) AS BIGINT)
  FROM pull_request_comment_refusals
 WHERE repository_id = CAST(@repository_id AS BIGINT) AND number = CAST(@number AS BIGINT)
   AND body_hash = CAST(@body_hash AS TEXT);

-- name: RecordPullRequestCommentChecked :exec
-- A pull request's jobs checked against its comment at @checked_at (empty keeps the last), and
-- the soonest it is looked at again.
INSERT INTO pull_request_comments (repository_id, number, checked_at, next_at)
VALUES (CAST(@repository_id AS BIGINT), CAST(@number AS BIGINT), CAST(@checked_at AS TEXT),
        CAST(@next_at AS TEXT))
ON CONFLICT (repository_id, number) DO UPDATE
   SET checked_at = CASE WHEN excluded.checked_at = '' THEN pull_request_comments.checked_at
                         ELSE excluded.checked_at END,
       next_at = excluded.next_at;

-- name: RecordPullRequestCommentCreateAsked :exec
-- billet is about to ask GitHub to create a pull request's comment: written, under the
-- controller's fence, before the create is sent.
INSERT INTO pull_request_comments (repository_id, number, create_asked_at)
VALUES (CAST(@repository_id AS BIGINT), CAST(@number AS BIGINT), CAST(@create_asked_at AS TEXT))
ON CONFLICT (repository_id, number) DO UPDATE SET create_asked_at = excluded.create_asked_at;

-- name: RecordPullRequestComment :exec
-- billet's comment on one pull request as GitHub holds it: its id, the digest of its body, when
-- that was written and checked, the soonest it is looked at again, and no create still asked.
INSERT INTO pull_request_comments (repository_id, number, comment_id, body_hash, written_at, checked_at, next_at,
                                   create_asked_at)
VALUES (CAST(@repository_id AS BIGINT), CAST(@number AS BIGINT), CAST(@comment_id AS BIGINT),
        CAST(@body_hash AS TEXT), CAST(@written_at AS TEXT), CAST(@checked_at AS TEXT), CAST(@next_at AS TEXT), '')
ON CONFLICT (repository_id, number) DO UPDATE
   SET comment_id = excluded.comment_id, body_hash = excluded.body_hash, written_at = excluded.written_at,
       checked_at = excluded.checked_at, next_at = excluded.next_at, create_asked_at = '';

-- name: RecordPullRequestBodyRefused :exec
-- A body GitHub refused for one pull request, by its digest: none refused is sent again.
INSERT INTO pull_request_comment_refusals (repository_id, number, body_hash, refused_at)
VALUES (CAST(@repository_id AS BIGINT), CAST(@number AS BIGINT), CAST(@body_hash AS TEXT),
        CAST(@refused_at AS TEXT))
ON CONFLICT (repository_id, number, body_hash) DO NOTHING;

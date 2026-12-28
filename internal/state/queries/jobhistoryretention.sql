-- Job history retention (#2519): a finished job's whole record, deleted once it is
-- older than server.job_history_retention and nothing still needs it.
--
-- ONE RULE, SPELLED THREE TIMES. What may go is the same predicate in
-- CountTrimmableJobs, ListTrimmableJobs and ReadTrimmableBatch, held identical by
-- TestTheTrimsRuleIsOneRule: the first says it, the second lists on a read, and the
-- third asks again inside the transaction that deletes.
--
-- WHAT IT ASKS: finished before the cutoff; its lease closed, which an open one, one in
-- custody, teardown or quarantine is not; numbered for the usage export, and below the
-- number the caller names (the confirmed one, where usage is exported); for a CodeBuild
-- job, by its history's word or its lease's, finished before the moment the caller proved every staged registration was swept
-- up to, since the sweep never removes one whose lease it does not know; and named by no
-- pool runner, completion, hold, stranded recovery, force-destroy or alert unsettled.
--
-- queued_at IS ONLY WHAT THE INDEX FINDS CANDIDATES BY: a job finishes after it queued,
-- so it leaves none out. The usage number is written + 0 so that no engine walks the
-- whole kept history by ITS index instead, every ten minutes; and what names a lease
-- without an index on it is read once, as a list, and not once a job.

-- name: CountTrimmableJobs :one
-- How many jobs may go, and when the first and last of them finished.
SELECT CAST(COUNT(*) AS BIGINT) AS jobs,
       CAST(COALESCE(MIN(h.finished_at), '') AS TEXT) AS oldest,
       CAST(COALESCE(MAX(h.finished_at), '') AS TEXT) AS newest
  FROM job_history AS h
  JOIN leases AS l ON l.id = h.lease_id
 WHERE h.queued_at < CAST(@before AS TEXT)
   AND COALESCE(h.finished_at, '') <> '' AND h.finished_at < CAST(@before AS TEXT)
   AND l.phase IN ('done', 'failed')
   AND h.usage_seq + 0 > 0 AND h.usage_seq + 0 < CAST(@usage_before AS BIGINT)
   AND ((h.chosen_provider <> 'codebuild' AND l.chosen_provider <> 'codebuild')
        OR h.finished_at < CAST(@codebuild_before AS TEXT))
   AND NOT EXISTS (SELECT 1 FROM pool_runners AS p WHERE p.lease_id = h.lease_id)
   AND NOT EXISTS (SELECT 1 FROM pending_completions AS c WHERE c.lease_id = h.lease_id)
   AND NOT EXISTS (SELECT 1 FROM lease_holds AS o WHERE o.lease_id = h.lease_id AND o.ended_at = '')
   AND h.lease_id NOT IN (SELECT r.lease_id FROM stranded_recoveries AS r
                           WHERE r.state IN ('cancelling', 'rerunning'))
   AND NOT EXISTS (SELECT 1 FROM force_destroy_target AS f
                    WHERE f.lease_id = h.lease_id AND f.state = 'pending')
   AND h.lease_id NOT IN (SELECT a.lease_id FROM alert_outbox AS a WHERE a.state = 'pending');

-- name: CountAgedJobs :one
-- Every job older than the cutoff, whether it may go or not, and how many of those are
-- past the usage number the caller names: what a preview says no export holds.
SELECT CAST(COUNT(*) AS BIGINT) AS jobs,
       CAST(COALESCE(SUM(CASE WHEN h.usage_seq > CAST(@usage_before AS BIGINT) THEN 1 ELSE 0 END), 0)
            AS BIGINT) AS unconfirmed
  FROM job_history AS h
 WHERE h.queued_at < CAST(@before AS TEXT)
   AND (COALESCE(h.finished_at, '') = '' OR h.finished_at < CAST(@before AS TEXT));

-- name: ListTrimmableJobs :many
-- At most max_rows jobs that may go, the oldest queued first.
SELECT h.lease_id
  FROM job_history AS h
  JOIN leases AS l ON l.id = h.lease_id
 WHERE h.queued_at < CAST(@before AS TEXT)
   AND COALESCE(h.finished_at, '') <> '' AND h.finished_at < CAST(@before AS TEXT)
   AND l.phase IN ('done', 'failed')
   AND h.usage_seq + 0 > 0 AND h.usage_seq + 0 < CAST(@usage_before AS BIGINT)
   AND ((h.chosen_provider <> 'codebuild' AND l.chosen_provider <> 'codebuild')
        OR h.finished_at < CAST(@codebuild_before AS TEXT))
   AND NOT EXISTS (SELECT 1 FROM pool_runners AS p WHERE p.lease_id = h.lease_id)
   AND NOT EXISTS (SELECT 1 FROM pending_completions AS c WHERE c.lease_id = h.lease_id)
   AND NOT EXISTS (SELECT 1 FROM lease_holds AS o WHERE o.lease_id = h.lease_id AND o.ended_at = '')
   AND h.lease_id NOT IN (SELECT r.lease_id FROM stranded_recoveries AS r
                           WHERE r.state IN ('cancelling', 'rerunning'))
   AND NOT EXISTS (SELECT 1 FROM force_destroy_target AS f
                    WHERE f.lease_id = h.lease_id AND f.state = 'pending')
   AND h.lease_id NOT IN (SELECT a.lease_id FROM alert_outbox AS a WHERE a.state = 'pending')
 ORDER BY h.queued_at, h.lease_id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ReadTrimmableBatch :many
-- Those of a packed list (internal/alloc packLeaseIDs) that may still go, asked in the
-- transaction that deletes them.
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest <> ''
)
SELECT h.lease_id, CAST(COALESCE(h.request_id, 0) AS BIGINT) AS request_id, h.usage_seq,
       CAST(COALESCE(h.finished_at, '') AS TEXT) AS finished_at
  FROM ids
  JOIN job_history AS h ON h.lease_id = ids.id
  JOIN leases AS l ON l.id = h.lease_id
 WHERE h.queued_at < CAST(@before AS TEXT)
   AND COALESCE(h.finished_at, '') <> '' AND h.finished_at < CAST(@before AS TEXT)
   AND l.phase IN ('done', 'failed')
   AND h.usage_seq + 0 > 0 AND h.usage_seq + 0 < CAST(@usage_before AS BIGINT)
   AND ((h.chosen_provider <> 'codebuild' AND l.chosen_provider <> 'codebuild')
        OR h.finished_at < CAST(@codebuild_before AS TEXT))
   AND NOT EXISTS (SELECT 1 FROM pool_runners AS p WHERE p.lease_id = h.lease_id)
   AND NOT EXISTS (SELECT 1 FROM pending_completions AS c WHERE c.lease_id = h.lease_id)
   AND NOT EXISTS (SELECT 1 FROM lease_holds AS o WHERE o.lease_id = h.lease_id AND o.ended_at = '')
   AND h.lease_id NOT IN (SELECT r.lease_id FROM stranded_recoveries AS r
                           WHERE r.state IN ('cancelling', 'rerunning'))
   AND NOT EXISTS (SELECT 1 FROM force_destroy_target AS f
                    WHERE f.lease_id = h.lease_id AND f.state = 'pending')
   AND h.lease_id NOT IN (SELECT a.lease_id FROM alert_outbox AS a WHERE a.state = 'pending');

-- name: TrimJobUsage :exec
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest <> ''
)
DELETE FROM job_usage WHERE lease_id IN (SELECT id FROM ids);

-- name: TrimJobSeries :exec
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest <> ''
)
DELETE FROM job_series WHERE lease_id IN (SELECT id FROM ids);

-- name: TrimJobRunWindows :exec
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest <> ''
)
DELETE FROM job_run_windows WHERE lease_id IN (SELECT id FROM ids);

-- name: TrimJobDestinations :exec
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest <> ''
)
DELETE FROM job_destinations WHERE lease_id IN (SELECT id FROM ids);

-- name: TrimJobDestinationOpenings :exec
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest <> ''
)
DELETE FROM job_destination_openings WHERE lease_id IN (SELECT id FROM ids);

-- name: TrimJobGuestReports :exec
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest <> ''
)
DELETE FROM job_guest_reports WHERE lease_id IN (SELECT id FROM ids);

-- name: TrimJobGuestMemory :exec
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest <> ''
)
DELETE FROM job_guest_memory WHERE lease_id IN (SELECT id FROM ids);

-- name: TrimJobEgress :exec
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest <> ''
)
DELETE FROM job_egress WHERE lease_id IN (SELECT id FROM ids);

-- name: TrimJobTestResults :exec
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest <> ''
)
DELETE FROM job_test_results WHERE lease_id IN (SELECT id FROM ids);

-- name: TrimLeaseRunnerEnds :exec
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest <> ''
)
DELETE FROM lease_runner_ends WHERE lease_id IN (SELECT id FROM ids);

-- name: TrimJobHistory :execrows
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest <> ''
)
DELETE FROM job_history WHERE lease_id IN (SELECT id FROM ids);

-- name: TrimLeases :execrows
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest <> ''
)
DELETE FROM leases WHERE id IN (SELECT id FROM ids) AND phase IN ('done', 'failed');

-- name: TrimJobIdentities :execrows
-- At most max_rows scheduler ids of GitHub jobs from from_id up, the oldest first.
--
-- FOUND BY THE ID, WHICH IS AN AGE. Each new id is one below the lowest there is, across
-- both tables, so every id above a deleted job's was made before it was, and that is how
-- the ids of jobs that never took a lease go too.
--
-- THE LOWEST ID STAYS, whatever its age: the next one is counted from it, and without it
-- billet would hand out a number a finished job already had. So does one that open work
-- still names.
DELETE FROM job_identities
 WHERE internal_id IN (
    SELECT i.internal_id FROM job_identities AS i
     WHERE i.internal_id >= CAST(@from_id AS BIGINT)
       AND i.internal_id > (SELECT MIN(n.lowest)
                              FROM (SELECT MIN(internal_id) AS lowest FROM job_identities
                                    UNION ALL
                                    SELECT MIN(internal_id) AS lowest FROM pool_slot_identities) AS n)
       AND NOT EXISTS (SELECT 1 FROM leases AS l
                        WHERE l.request_id = i.internal_id AND l.phase NOT IN ('done','failed'))
       AND NOT EXISTS (SELECT 1 FROM pending_completions AS c
                        WHERE c.request_id = i.internal_id OR c.job_id = i.job_id)
       AND NOT EXISTS (SELECT 1 FROM kept_assignments AS k WHERE k.job_id = i.job_id)
       AND NOT EXISTS (SELECT 1 FROM pool_runners AS p
                        WHERE p.launch_request_id = i.internal_id OR p.actual_request_id = i.internal_id
                           OR p.job_id = i.job_id)
     ORDER BY i.internal_id DESC
     LIMIT CAST(@max_rows AS BIGINT));

-- name: TrimPoolSlotIdentities :execrows
-- The pool slots' scheduler ids, by TrimJobIdentities' rule.
DELETE FROM pool_slot_identities
 WHERE internal_id IN (
    SELECT i.internal_id FROM pool_slot_identities AS i
     WHERE i.internal_id >= CAST(@from_id AS BIGINT)
       AND i.internal_id > (SELECT MIN(n.lowest)
                              FROM (SELECT MIN(internal_id) AS lowest FROM job_identities
                                    UNION ALL
                                    SELECT MIN(internal_id) AS lowest FROM pool_slot_identities) AS n)
       AND NOT EXISTS (SELECT 1 FROM leases AS l
                        WHERE l.id = i.lease_id AND l.phase NOT IN ('done','failed'))
       AND NOT EXISTS (SELECT 1 FROM pending_completions AS c
                        WHERE c.request_id = i.internal_id OR c.lease_id = i.lease_id)
       AND NOT EXISTS (SELECT 1 FROM pool_runners AS p
                        WHERE p.launch_request_id = i.internal_id OR p.actual_request_id = i.internal_id
                           OR p.lease_id = i.lease_id)
     ORDER BY i.internal_id DESC
     LIMIT CAST(@max_rows AS BIGINT));

-- name: TrimStrandedRecoveries :execrows
-- At most max_rows settled recoveries of runs older than the cutoff. One recovery a run is
-- what its row holds, and no run lasts as long as the shortest retention.
DELETE FROM stranded_recoveries
 WHERE (repo, run_id, run_attempt) IN (
    SELECT s.repo, s.run_id, s.run_attempt FROM stranded_recoveries AS s
     WHERE s.state NOT IN ('cancelling', 'rerunning') AND s.settled_at <> ''
       AND s.settled_at < CAST(@before AS TEXT)
     LIMIT CAST(@max_rows AS BIGINT));

-- name: TrimJobReruns :execrows
-- At most max_rows settled re-runs, for TrimStrandedRecoveries' reason.
DELETE FROM job_reruns
 WHERE (repo, run_id, run_attempt) IN (
    SELECT s.repo, s.run_id, s.run_attempt FROM job_reruns AS s
     WHERE s.settled_at <> '' AND s.settled_at < CAST(@before AS TEXT)
     LIMIT CAST(@max_rows AS BIGINT));

-- name: TrimRunPullRequests :exec
-- What the first max_rows runs read before the cutoff listed as their pull requests: the
-- same runs, in the same order, whose reads TrimRunPullRequestReads deletes after it.
DELETE FROM run_pull_requests
 WHERE (repository_id, run_id) IN (
    SELECT s.repository_id, s.run_id FROM run_pull_request_reads AS s
     WHERE s.read_at < CAST(@before AS TEXT)
     ORDER BY s.repository_id, s.run_id
     LIMIT CAST(@max_rows AS BIGINT));

-- name: TrimRunPullRequestReads :execrows
DELETE FROM run_pull_request_reads
 WHERE (repository_id, run_id) IN (
    SELECT s.repository_id, s.run_id FROM run_pull_request_reads AS s
     WHERE s.read_at < CAST(@before AS TEXT)
     ORDER BY s.repository_id, s.run_id
     LIMIT CAST(@max_rows AS BIGINT));

-- name: RecordJobHistoryTrim :exec
-- What one batch deleted, added to what was deleted before.
INSERT INTO job_history_trims (id, jobs, first_at, last_at, finished_through, usage_through)
VALUES (1, @jobs, @at, @at, @finished_through, @usage_through)
ON CONFLICT (id) DO UPDATE SET
  jobs = job_history_trims.jobs + excluded.jobs,
  last_at = excluded.last_at,
  finished_through = CASE WHEN excluded.finished_through > job_history_trims.finished_through
                          THEN excluded.finished_through ELSE job_history_trims.finished_through END,
  usage_through = CASE WHEN excluded.usage_through > job_history_trims.usage_through
                       THEN excluded.usage_through ELSE job_history_trims.usage_through END;

-- name: ReadJobHistoryTrim :one
SELECT jobs, first_at, last_at, finished_through, usage_through FROM job_history_trims WHERE id = 1;

-- name: RecordUsageConfirmed :exec
INSERT INTO usage_confirmed (id, usage_seq, lease_id, usage_mark, confirmed_at)
VALUES (1, @usage_seq, @lease_id, @usage_mark, @confirmed_at)
ON CONFLICT (id) DO UPDATE SET
  usage_seq = excluded.usage_seq, lease_id = excluded.lease_id,
  usage_mark = excluded.usage_mark, confirmed_at = excluded.confirmed_at;

-- name: ReadUsageConfirmed :one
SELECT usage_seq, lease_id, usage_mark, confirmed_at FROM usage_confirmed WHERE id = 1;

-- Run windows: what a job's series says of its run, kept small beside the
-- series (migration 162, #2104).

-- name: RecordJobRunWindows :execrows
-- Keep what jobs' series say of their runs, as the control plane's sweep or the
-- backfill derived each from its series (#2104), each for the window it was
-- derived over: only where the series is still kept and the job's history still
-- holds that window, both found by their primary keys, so a row never outlives
-- its series' retirement nor stands for a window its history no longer holds.
-- A row for the same lease is replaced, since the only row the sweep derives
-- again is one whose window its history moved from.
--
-- ONE STATEMENT FOR A BATCH, as RecordJobGuestMemories is: the caller packs the
-- rows into one string of fixed-width records (internal/alloc packRunWindows:
-- the lease id space-padded to 64 characters, the start and the result each
-- space-padded to 40, the readable flag's 0 or 1, then the span, the covered
-- time, the inner span, the inner covered time and the inner CPU as 19
-- zero-padded digits each or 19 spaces where there is none, 240 characters a
-- row), and each step of the recursive slot list carries the rest. Every row
-- is of @revision, the derivation's.
--
-- A ROW ALREADY KEPT FOR THE SAME WINDOW AND REVISION IS LEFT AS IT IS, and is
-- not counted: a sweep and a backfill that both read a lease as due write it
-- once between them.
WITH RECURSIVE slot (n, rec, rest) AS (
    SELECT 0, substr(CAST(@packed AS TEXT), 1, 240),
           substr(CAST(@packed AS TEXT), 241)
     WHERE 0 < CAST(@row_count AS BIGINT)
    UNION ALL
    SELECT n + 1, substr(rest, 1, 240), substr(rest, 241)
      FROM slot WHERE n + 1 < CAST(@row_count AS BIGINT)
),
derived (lease_id, started_at, result_at, readable, span_ns, covered_ns,
         inner_span_ns, inner_covered_ns, inner_cpu_us) AS (
    SELECT rtrim(substr(rec, 1, 64)), rtrim(substr(rec, 65, 40)),
           rtrim(substr(rec, 105, 40)),
           CAST(substr(rec, 145, 1) AS BIGINT),
           CAST(NULLIF(rtrim(substr(rec, 146, 19)), '') AS BIGINT),
           CAST(NULLIF(rtrim(substr(rec, 165, 19)), '') AS BIGINT),
           CAST(NULLIF(rtrim(substr(rec, 184, 19)), '') AS BIGINT),
           CAST(NULLIF(rtrim(substr(rec, 203, 19)), '') AS BIGINT),
           CAST(NULLIF(rtrim(substr(rec, 222, 19)), '') AS BIGINT)
      FROM slot
)
INSERT INTO job_run_windows
     (lease_id, started_at, result_at, revision, readable, span_ns, covered_ns,
      inner_span_ns, inner_covered_ns, inner_cpu_us)
SELECT d.lease_id, d.started_at, d.result_at, CAST(@revision AS BIGINT), d.readable, d.span_ns,
       d.covered_ns, d.inner_span_ns, d.inner_covered_ns, d.inner_cpu_us
  FROM derived d
 WHERE EXISTS (SELECT 1 FROM job_series s WHERE s.lease_id = d.lease_id)
   AND EXISTS (SELECT 1 FROM job_history h
                WHERE h.lease_id = d.lease_id AND h.started_at = d.started_at
                  AND h.result_at = d.result_at)
ON CONFLICT (lease_id) DO UPDATE
   SET started_at = excluded.started_at, result_at = excluded.result_at,
       revision = excluded.revision,
       readable = excluded.readable, span_ns = excluded.span_ns,
       covered_ns = excluded.covered_ns, inner_span_ns = excluded.inner_span_ns,
       inner_covered_ns = excluded.inner_covered_ns,
       inner_cpu_us = excluded.inner_cpu_us
 WHERE job_run_windows.started_at != excluded.started_at
    OR job_run_windows.result_at != excluded.result_at
    OR job_run_windows.revision != excluded.revision;

-- name: ListJobRunWindowPage :many
-- A page of the kept series, the next @max_rows in lease id order after
-- @after_lease, for the sweep and `billet jobs run-windows backfill` (#2104):
-- each lease, whether a run window is due for it (it has a start and a result,
-- and no row for that window of @revision, the derivation's), and, only where
-- one is, its window and its series' bytes, which the sweep derives the row
-- from.
--
-- A SERIES LONGER THAN @max_encoded IS NOT READ: its text comes back empty and
-- oversized says why, so a damaged row cannot make the sweep allocate more than
-- a page of series is bounded to; a reader reads it as it always did.
--
-- THE PAGE IS OF SERIES, NOT OF SERIES WITHOUT A ROW, so a pass over a ledger
-- whose every series has one reads a bounded range of keys a transaction rather
-- than walk every key in one; and a series not due is not joined, so none of
-- its bytes is read.
WITH page AS (
    SELECT lease_id FROM job_series
     WHERE lease_id > CAST(@after_lease AS TEXT)
     ORDER BY lease_id
     LIMIT CAST(@max_rows AS BIGINT)
),
due AS (
    SELECT p.lease_id, h.started_at, h.result_at
      FROM page p
      JOIN job_history h ON h.lease_id = p.lease_id
      LEFT JOIN job_run_windows w ON w.lease_id = p.lease_id
     WHERE h.started_at IS NOT NULL AND h.result_at != ''
       AND (w.lease_id IS NULL OR w.started_at != h.started_at
            OR w.result_at != h.result_at
            OR w.revision != CAST(@revision AS BIGINT))
)
SELECT p.lease_id,
       CAST(CASE WHEN d.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS due,
       COALESCE(d.started_at, '') AS started_at,
       COALESCE(d.result_at, '') AS result_at,
       CAST(COALESCE(s.codec, 0) AS BIGINT) AS codec,
       CAST(CASE WHEN length(s.series) > CAST(@max_encoded AS BIGINT) THEN 1 ELSE 0 END AS BIGINT) AS oversized,
       CAST(CASE WHEN length(s.series) > CAST(@max_encoded AS BIGINT) THEN '' ELSE COALESCE(s.series, '') END AS TEXT) AS series
  FROM page p
  LEFT JOIN due d ON d.lease_id = p.lease_id
  LEFT JOIN job_series s ON s.lease_id = p.lease_id AND d.lease_id IS NOT NULL
 ORDER BY p.lease_id;

-- Guest reports: what the agent inside a job's guest told the node, the
-- guest's own unverified view (migration 60).

-- name: RecordJobGuestReport :execrows
-- Keep the first guest report for a lease.
--
-- DO NOTHING ON CONFLICT, for RecordJobUsage's reason: a retry after a lost
-- answer carries the same report, and a second is not allowed to replace the
-- first. The epoch fence is the caller's, in the same transaction. The arrival
-- times are NULL where no batch arrived.
INSERT INTO job_guest_reports
     (lease_id, node, recorded_at, agent_version, agent_schema, codec, data,
      accepted, refused, dropped_bytes, hello, final_seen, node_restarted,
      first_received_at, last_received_at)
VALUES (@lease_id, @node, @recorded_at, @agent_version, @agent_schema, @codec,
        @data, @accepted, @refused, @dropped_bytes, @hello, @final_seen,
        @node_restarted, @first_received_at, @last_received_at)
ON CONFLICT (lease_id) DO NOTHING;

-- name: ReadJobGuestReport :one
-- One lease's guest report. sql.ErrNoRows means none was kept, which a reader
-- says rather than printing an empty report.
SELECT lease_id, node, recorded_at, agent_version, agent_schema, codec, data,
       accepted, refused, dropped_bytes, hello, final_seen, node_restarted,
       first_received_at, last_received_at
  FROM job_guest_reports WHERE lease_id = @lease_id;

-- name: RecordJobGuestMemories :execrows
-- Keep jobs' guest memory peaks, as a node or the backfill derived each from
-- its report (#1043), each once: ON CONFLICT DO NOTHING, as a report itself is,
-- and only where the report is still kept, found by its primary key, so a peak
-- never outlives its report's retirement and no report's bytes are read.
--
-- ONE STATEMENT FOR A BATCH, as RecordJobDestinations is: the caller packs the
-- rows into one string of fixed-width records (internal/alloc
-- packGuestMemories: the lease id space-padded to 64 characters, the kept-whole
-- flag's 1, the sample count as 19 zero-padded digits, then the peak's used and
-- total bytes the same way or 19 spaces each where no sample said one, 122
-- characters a row),
-- and each step of the recursive slot list carries the rest.
WITH RECURSIVE slot (n, rec, rest) AS (
    SELECT 0, substr(CAST(@packed AS TEXT), 1, 122),
           substr(CAST(@packed AS TEXT), 123)
     WHERE 0 < CAST(@row_count AS BIGINT)
    UNION ALL
    SELECT n + 1, substr(rest, 1, 122), substr(rest, 123)
      FROM slot WHERE n + 1 < CAST(@row_count AS BIGINT)
)
INSERT INTO job_guest_memory (lease_id, kept_whole, samples, peak_used_bytes, peak_total_bytes)
SELECT rtrim(substr(rec, 1, 64)),
       CAST(substr(rec, 65, 1) AS BIGINT),
       CAST(substr(rec, 66, 19) AS BIGINT),
       CAST(NULLIF(rtrim(substr(rec, 85, 19)), '') AS BIGINT),
       CAST(NULLIF(rtrim(substr(rec, 104, 19)), '') AS BIGINT)
  FROM slot
 WHERE EXISTS (SELECT 1 FROM job_guest_reports g WHERE g.lease_id = rtrim(substr(slot.rec, 1, 64)))
ON CONFLICT (lease_id) DO NOTHING;

-- name: ListJobGuestReportMemoryPage :many
-- A page of the kept guest reports, the next @max_rows in lease id order after
-- @after_lease, for `billet jobs guest-memory backfill` (#1043): each lease, whether
-- its memory peak is kept, and, only where it is not, the report's bytes and what
-- the node counted, which the backfill judges and derives the peak from as the node
-- would have.
--
-- THE PAGE IS OF REPORTS, NOT OF REPORTS WITHOUT A PEAK, so a rerun over a ledger
-- whose every report has one reads a bounded range of keys a transaction rather
-- than walk every key in one; and a report with a peak is not joined, so none of
-- its bytes is read.
WITH page AS (
    SELECT lease_id FROM job_guest_reports
     WHERE lease_id > CAST(@after_lease AS TEXT)
     ORDER BY lease_id
     LIMIT CAST(@max_rows AS BIGINT)
)
SELECT p.lease_id,
       CAST(CASE WHEN m.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS has_memory,
       CAST(COALESCE(g.codec, 0) AS BIGINT) AS codec,
       COALESCE(g.data, '') AS data,
       CAST(COALESCE(g.accepted, 0) AS BIGINT) AS accepted,
       CAST(COALESCE(g.final_seen, 0) AS BIGINT) AS final_seen,
       CAST(COALESCE(g.node_restarted, 0) AS BIGINT) AS node_restarted
  FROM page p
  LEFT JOIN job_guest_memory m ON m.lease_id = p.lease_id
  LEFT JOIN job_guest_reports g ON g.lease_id = p.lease_id AND m.lease_id IS NULL
 ORDER BY p.lease_id;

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

-- name: ListJobGuestReportsWithoutMemory :many
-- A page of the guest reports kept with no memory peak beside them yet, oldest
-- lease id first after @after_lease, for `billet jobs guest-memory backfill`
-- (#1043): each report's bytes and what the node counted, which the backfill
-- judges and derives the peak from as the node would have.
SELECT g.lease_id, g.codec, g.data, g.accepted, g.final_seen, g.node_restarted
  FROM job_guest_reports g
  LEFT JOIN job_guest_memory m ON m.lease_id = g.lease_id
 WHERE m.lease_id IS NULL
   AND g.lease_id > CAST(@after_lease AS TEXT)
 ORDER BY g.lease_id
 LIMIT CAST(@max_rows AS BIGINT);

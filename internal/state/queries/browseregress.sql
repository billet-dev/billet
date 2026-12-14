-- A browser session's measured egress address (#1565, migration 157).

-- name: InsertBrowserSessionEgressProbe :execrows
-- Makes a session's probe, once: a session that has one keeps it, so a start asked again sends
-- the same probe.
INSERT INTO browser_session_egress (session_id, probe, created_at)
VALUES (@session_id, @probe, @created_at)
ON CONFLICT (session_id) DO NOTHING;

-- name: ReadBrowserSessionEgress :many
-- A session's probe and what it measured: no row for a session no probe was made for.
SELECT session_id, probe, address, created_at, measured_at
  FROM browser_session_egress
 WHERE session_id = @session_id;

-- name: AwaitingBrowserSessionEgress :many
-- The session whose probe @probe is, while its address is unrecorded and the probe was made at or
-- after @made_after: read before a record takes the writer.
SELECT session_id
  FROM browser_session_egress
 WHERE probe = @probe AND address = '' AND created_at >= CAST(@made_after AS TEXT);

-- name: RecordBrowserSessionEgress :execrows
-- Records the address the edge saw for the session holding @probe, once, and only for a probe
-- made at or after @made_after: a recorded address is never replaced.
UPDATE browser_session_egress
   SET address = CAST(@address AS TEXT), measured_at = CAST(@at AS TEXT)
 WHERE probe = @probe AND address = '' AND created_at >= CAST(@made_after AS TEXT);

-- name: ForgetBrowserSessionEgressBefore :execrows
-- Forgets at most @max_rows sessions' measured addresses whose session ended before @before, or
-- whose session row is gone and whose probe was made before it.
DELETE FROM browser_session_egress
 WHERE session_id IN (
    SELECT e.session_id
      FROM browser_session_egress e
      LEFT JOIN browser_sessions s ON s.id = e.session_id
     WHERE (s.id IS NULL AND e.created_at < CAST(@before AS TEXT))
        OR (s.ended_at <> '' AND s.ended_at < CAST(@before AS TEXT))
     LIMIT CAST(@max_rows AS BIGINT));

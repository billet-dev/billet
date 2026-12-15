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
-- whose session row is gone and whose probe was made before it. NEVER THE ADDRESS OF A SESSION
-- THAT WROTE A CONTEXT'S READY VERSION: that is the context's last address (#1565), kept as long
-- as the version is its context's (a deleted context's, until its versions are removed once their
-- objects are proved gone), read by the context's own key.
DELETE FROM browser_session_egress
 WHERE session_id IN (
    SELECT e.session_id
      FROM browser_session_egress e
      LEFT JOIN browser_sessions s ON s.id = e.session_id
     WHERE ((s.id IS NULL AND e.created_at < CAST(@before AS TEXT))
        OR (s.ended_at <> '' AND s.ended_at < CAST(@before AS TEXT)))
       AND NOT EXISTS (
           SELECT 1
             FROM browser_context_versions v
             JOIN browser_contexts c ON c.id = v.context_id AND c.ready_version = v.id
            WHERE v.session_id = e.session_id)
     LIMIT CAST(@max_rows AS BIGINT));

-- name: ListBrowserContextRuns :many
-- One application's context's runs, every session started from it (a keep-alive's among them:
-- whether a session persisted is not kept once it ends without a save), newest first, from before the place (@before_at, @before_id) in their order of (created_at, id)
-- descending: each with its measured egress (#1565) and its keep-alive run's answer (#1032), a
-- left join each, so a run neither was kept for is still listed. probed and run_kept say whether
-- each joined row exists, apart from what it holds.
SELECT s.id, s.state, s.keep_alive_run, s.release_reason, s.created_at, s.started_at, s.ended_at,
       s.egress_preference,
       CAST(CASE WHEN e.session_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS probed,
       CAST(COALESCE(e.address, '') AS TEXT) AS egress_address,
       CAST(COALESCE(e.measured_at, '') AS TEXT) AS egress_measured_at,
       CAST(CASE WHEN k.id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS run_kept,
       CAST(COALESCE(k.answer, '') AS TEXT) AS answer,
       CAST(COALESCE(k.reason, '') AS TEXT) AS reason
  FROM browser_sessions s
  LEFT JOIN browser_session_egress e ON e.session_id = s.id
  LEFT JOIN browser_keepalive_runs k ON k.id = s.keep_alive_run AND s.keep_alive_run <> ''
 WHERE s.context_id = CAST(@context_id AS TEXT)
   AND s.application_id = CAST(@application_id AS TEXT)
   AND (s.created_at, s.id) < (CAST(@before_at AS TEXT), @before_id)
 ORDER BY s.created_at DESC, s.id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: RecordNodeEgress :exec
-- The host the session holding @probe was placed on leaves from @address, measured at @at: its
-- most recent measurement, replacing an earlier one alone (migration 161).
INSERT INTO node_egress (node, address, measured_at, session_id)
SELECT c.node, CAST(@address AS TEXT), CAST(@at AS TEXT), s.id
  FROM browser_session_egress e
  JOIN browser_sessions s ON s.id = e.session_id
  JOIN workspace_computes c ON c.id = s.compute_id
 WHERE e.probe = @probe AND c.node <> ''
ON CONFLICT (node) DO UPDATE
   SET address = excluded.address, measured_at = excluded.measured_at, session_id = excluded.session_id
 WHERE node_egress.measured_at <= excluded.measured_at;

-- name: ListNodesAtEgress :many
-- The hosts that stand whose most recently measured address is @address: where a context whose last
-- address it is would leave from it, as far as billet last measured. A decommissioned host is none.
SELECT e.node
  FROM node_egress e
  JOIN nodes n ON n.name = e.node
 WHERE e.address = @address AND n.decommissioned_at = ''
 ORDER BY e.node;

-- name: ReadBrowserSessionEgressByProbe :many
-- The session whose probe @probe is, with what it recorded, if the probe was made at or after
-- @made_after: a strict start asked again presents its probe a second time.
SELECT session_id, probe, address, created_at, measured_at
  FROM browser_session_egress
 WHERE probe = @probe AND created_at >= CAST(@made_after AS TEXT);

-- name: ListApplicationKeepAliveAnswers :many
-- An application's keep-alive runs that started a session, after the place (@after_at, @after_id) in
-- their order of (created_at, id), oldest first, each with its standing context's external id, its
-- answer and its session's measured egress (#1565): what its re-login report reads, bounded by its
-- own keep-alives' cadence, never by its sessions or another application's runs. Served by
-- browser_keepalive_runs_application_started_idx (migration 164) in its order.
SELECT k.id, k.context_id, k.session_id, k.answer, k.reason, k.created_at, c.external_id,
       CAST(CASE WHEN e.session_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS probed,
       CAST(COALESCE(e.address, '') AS TEXT) AS egress_address,
       CAST(COALESCE(e.measured_at, '') AS TEXT) AS egress_measured_at
  FROM browser_keepalive_runs k
  JOIN browser_sessions s ON s.id = k.session_id AND s.application_id = k.application_id
                         AND s.context_id = k.context_id
  JOIN browser_contexts c ON c.id = k.context_id AND c.application_id = k.application_id AND c.deleted_at = ''
  LEFT JOIN browser_session_egress e ON e.session_id = k.session_id
 WHERE k.session_id <> '' AND k.application_id = @application_id
   AND (k.created_at, k.id) > (CAST(@after_at AS TEXT), @after_id)
 ORDER BY k.created_at, k.id
 LIMIT CAST(@max_rows AS BIGINT);

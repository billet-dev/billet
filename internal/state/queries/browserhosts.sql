-- The hostnames a browser session's requests named, recorded for its application's operator
-- (migration 154, #1587): the operator's window, a recording session's record made with the
-- session, and the hosts its browser said it reached, read once before its release and
-- forgotten seven days after its session ended.

-- name: SetApplicationHostRecording :exec
-- Opens or moves an application's window: sessions recorded before @until record their hosts.
INSERT INTO application_host_recording (application_id, until, set_by, set_at)
VALUES (@application_id, @until, @set_by, @set_at)
ON CONFLICT (application_id) DO UPDATE
   SET until = excluded.until, set_by = excluded.set_by, set_at = excluded.set_at;

-- name: ClearApplicationHostRecording :execrows
-- Closes an application's window; sessions already recording go on recording.
DELETE FROM application_host_recording WHERE application_id = @application_id;

-- name: ReadApplicationHostRecording :many
-- An application's window: no row when it has none.
SELECT application_id, until, set_by, set_at
  FROM application_host_recording
 WHERE application_id = @application_id;

-- name: InsertBrowserSessionHostRecord :exec
INSERT INTO browser_session_host_records (session_id, application_id, created_at)
VALUES (@session_id, @application_id, @created_at);

-- name: ReadBrowserSessionHostRecord :many
-- A session's record: no row for a session that does not record.
SELECT session_id, application_id, state, reason, not_hostnames, dropped, created_at, read_at
  FROM browser_session_host_records
 WHERE session_id = @session_id;

-- name: MarkBrowserSessionHostsAsked :execrows
-- Says the session's browser is being asked, once: a record already asked or settled is kept.
UPDATE browser_session_host_records
   SET state = 'asked', read_at = CAST(@at AS TEXT)
 WHERE session_id = @session_id AND state = '';

-- name: UnmarkBrowserSessionHostsAsked :execrows
-- Gives back a read its node was proved never handed (#2316): a record asked goes back to be read,
-- and only one asked; one settled is kept.
UPDATE browser_session_host_records
   SET state = '', read_at = ''
 WHERE session_id = @session_id AND state = 'asked';

-- name: SettleBrowserSessionHostRecord :execrows
-- Settles a record recorded or unrecorded, once: the first settlement is kept.
UPDATE browser_session_host_records
   SET state = CAST(@state AS TEXT), reason = CAST(@reason AS TEXT),
       not_hostnames = CAST(@not_hostnames AS BIGINT), dropped = CAST(@dropped AS BIGINT),
       read_at = CAST(@at AS TEXT)
 WHERE session_id = @session_id AND state IN ('', 'asked');

-- name: InsertBrowserSessionHost :exec
INSERT INTO browser_session_hosts (session_id, host, requests, answered)
VALUES (@session_id, @host, @requests, @answered);

-- name: ListBrowserSessionHosts :many
SELECT session_id, host, requests, answered
  FROM browser_session_hosts
 WHERE session_id = @session_id
 ORDER BY host;

-- name: ListBrowserSessionHostRecordsOf :many
-- An application's recording sessions' records, newest first, at most @row_limit.
SELECT session_id, application_id, state, reason, not_hostnames, dropped, created_at, read_at
  FROM browser_session_host_records
 WHERE application_id = @application_id
 ORDER BY created_at DESC, session_id
 LIMIT CAST(@row_limit AS BIGINT);

-- name: ForgetBrowserSessionHostsBefore :execrows
-- Forgets the hosts of at most @max_rows sessions that ended before @before, or whose session
-- row is gone and whose record was made before it, among those with hosts left.
DELETE FROM browser_session_hosts
 WHERE session_id IN (
    SELECT r.session_id
      FROM browser_session_host_records r
      LEFT JOIN browser_sessions s ON s.id = r.session_id
     WHERE ((s.id IS NULL AND r.created_at < CAST(@before AS TEXT))
        OR (s.ended_at <> '' AND s.ended_at < CAST(@before AS TEXT)))
       AND EXISTS (SELECT 1 FROM browser_session_hosts h WHERE h.session_id = r.session_id)
     LIMIT CAST(@max_rows AS BIGINT));

-- name: ForgetBrowserSessionHostRecordsBefore :execrows
-- Forgets at most @max_rows records of sessions ended before @before, as the hosts above,
-- once none of their hosts is left.
DELETE FROM browser_session_host_records
 WHERE session_id IN (
    SELECT r.session_id
      FROM browser_session_host_records r
      LEFT JOIN browser_sessions s ON s.id = r.session_id
     WHERE ((s.id IS NULL AND r.created_at < CAST(@before AS TEXT))
        OR (s.ended_at <> '' AND s.ended_at < CAST(@before AS TEXT)))
       AND NOT EXISTS (SELECT 1 FROM browser_session_hosts h WHERE h.session_id = r.session_id)
     LIMIT CAST(@max_rows AS BIGINT));

-- name: ListRecordingSessionsOf :many
-- The sessions of an application that record their hosts, which its API's sessions say.
SELECT session_id
  FROM browser_session_host_records
 WHERE application_id = @application_id;

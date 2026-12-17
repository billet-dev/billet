-- Applications, their keys and what was done to them (migration 98, #1025). Nothing
-- here is a credential: a key is kept as its SHA-256.

-- name: CreateApplication :exec
-- One application, registered by an operator.
INSERT INTO applications (application_id, name, owner_id, owner_login, owner_type, max_contexts,
                          max_concurrent_sessions, max_sessions_per_minute, created_at, created_by)
VALUES (@application_id, @name, @owner_id, @owner_login, @owner_type, @max_contexts,
        @max_concurrent_sessions, @max_sessions_per_minute, @created_at, @created_by);

-- name: ReadApplication :one
-- One application by its id, standing or removed.
SELECT application_id, name, owner_id, owner_login, owner_type, max_contexts, max_concurrent_sessions,
       max_sessions_per_minute, created_at, created_by, removed_at, removed_by, embed_origins, event_seq,
       allowed_hosts
  FROM applications
 WHERE application_id = @application_id;

-- name: ReadStandingApplicationNamed :one
-- The standing application a name names: at most one, which the partial unique
-- index holds.
SELECT application_id, name, owner_id, owner_login, owner_type, max_contexts, max_concurrent_sessions,
       max_sessions_per_minute, created_at, created_by, removed_at, removed_by, embed_origins, event_seq,
       allowed_hosts
  FROM applications
 WHERE name = @name AND removed_at = '';

-- name: ListApplications :many
-- A page of the applications, standing ones first and each set newest first, so no
-- number of removals hides one that stands: what `billet applications list` prints.
-- The page begins after the cursor (#1113), a row's place in that order: whether
-- it stands (0) or was removed (1), when it was made and its id. A first page
-- passes a standing of -1, before every row.
SELECT application_id, name, owner_id, owner_login, owner_type, max_contexts, max_concurrent_sessions,
       max_sessions_per_minute, created_at, created_by, removed_at, removed_by, embed_origins, event_seq,
       allowed_hosts
  FROM applications
 WHERE CASE WHEN removed_at = '' THEN 0 ELSE 1 END > CAST(@after_standing AS BIGINT)
    OR (CASE WHEN removed_at = '' THEN 0 ELSE 1 END = CAST(@after_standing AS BIGINT)
        AND (created_at < CAST(@after_created AS TEXT)
             OR (created_at = CAST(@after_created AS TEXT) AND application_id < CAST(@after_id AS TEXT))))
 ORDER BY CASE WHEN removed_at = '' THEN 0 ELSE 1 END, created_at DESC, application_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: CountApplicationsOwnedAs :one
-- How many applications, standing or removed, an owner of a type owns: a ledger holding a Local
-- one is a developer's own `billet dev browsers`' (#1031), which no other control plane opens.
SELECT CAST(COUNT(*) AS BIGINT) AS applications
  FROM applications
 WHERE owner_type = @owner_type;

-- name: ReadApplicationOwnerID :one
-- The id an owner of a type that is billet's own space (an operator owner, ADR-065) holds: the one an
-- application ever owned by that login was given, or the next above every id of the type, from 1.
SELECT CAST(COALESCE(MAX(CASE WHEN owner_login = @owner_login THEN owner_id END), MAX(owner_id) + 1, 1)
            AS BIGINT) AS owner_id
  FROM applications
 WHERE owner_type = @owner_type;

-- name: SetApplicationQuotas :execrows
-- Sets a standing application's quotas; a removed one keeps what it had.
UPDATE applications
   SET max_contexts = CAST(@max_contexts AS BIGINT),
       max_concurrent_sessions = CAST(@max_concurrent_sessions AS BIGINT),
       max_sessions_per_minute = CAST(@max_sessions_per_minute AS BIGINT)
 WHERE application_id = @application_id AND removed_at = '';

-- name: SetApplicationEmbedOrigins :execrows
-- Sets a standing application's embed origins (#1026), space-separated and sorted; a
-- removed one keeps what it had, and frames nothing.
UPDATE applications
   SET embed_origins = CAST(@embed_origins AS TEXT)
 WHERE application_id = @application_id AND removed_at = '';

-- name: SetApplicationAllowedHosts :execrows
-- Sets a standing application's allowed hosts (#1031), space-separated and sorted, or
-- none; a removed one keeps what it had.
UPDATE applications
   SET allowed_hosts = CAST(@allowed_hosts AS TEXT)
 WHERE application_id = @application_id AND removed_at = '';

-- name: ReadBrowserSessionEmbedOrigins :many
-- The embed origins of the standing application a browser session is of, which the
-- session's viewer page names as its frame-ancestors: no row for a session that does not
-- exist or whose application was removed.
SELECT a.embed_origins
  FROM browser_sessions s
  JOIN applications a ON a.application_id = s.application_id
 WHERE s.id = @session_id AND a.removed_at = '';

-- name: RemoveApplication :execrows
-- Ends an application, once: an application already removed keeps its first end.
UPDATE applications
   SET removed_at = CAST(@removed_at AS TEXT), removed_by = CAST(@removed_by AS TEXT)
 WHERE application_id = @application_id AND removed_at = '';

-- name: CreateApplicationKey :exec
-- One key of an application, as its hash.
INSERT INTO application_keys (key_id, application_id, key_hash, display_prefix, label, scopes, created_at,
                              created_by, expires_at)
VALUES (@key_id, @application_id, @key_hash, @display_prefix, @label, @scopes, @created_at,
        @created_by, @expires_at);

-- name: CountStandingApplicationKeys :one
-- How many of one application's keys stand at @now (not revoked, not expired),
-- which bounds the keys one application holds.
SELECT CAST(COUNT(*) AS BIGINT) FROM application_keys
 WHERE application_id = @application_id AND revoked_at = ''
   AND (expires_at = '' OR expires_at > CAST(@now AS TEXT));

-- name: ReadApplicationKeyByHash :one
-- The key a hash names, with its application's name and whether it was removed:
-- what the edge reads at every request a key authenticates. sql.ErrNoRows is a key
-- never made, or one forgotten past retention; either way nobody.
SELECT k.key_id, k.application_id, k.display_prefix, k.label, k.scopes, k.created_at, k.created_by,
       k.expires_at, k.last_used_at, k.revoked_at, k.revoked_reason, k.revoked_by,
       a.name AS application_name, a.removed_at AS application_removed_at
  FROM application_keys k
  JOIN applications a ON a.application_id = k.application_id
 WHERE k.key_hash = @key_hash;

-- name: ReadApplicationKey :one
-- One key by its public id, as ReadApplicationKeyByHash reads it.
SELECT k.key_id, k.application_id, k.display_prefix, k.label, k.scopes, k.created_at, k.created_by,
       k.expires_at, k.last_used_at, k.revoked_at, k.revoked_reason, k.revoked_by,
       a.name AS application_name, a.removed_at AS application_removed_at
  FROM application_keys k
  JOIN applications a ON a.application_id = k.application_id
 WHERE k.key_id = @key_id;

-- name: ReadApplicationKeysByID :many
-- The keys of a batch of public ids, as ReadApplicationKey reads one, in one
-- statement whatever the batch's size (#1114): the watch's reconciliation of the
-- keys requests are using. The ids are packed end to end as ReadEdgeTokensByID's
-- are; an id that names no key answers no row.
WITH RECURSIVE ids (id, rest) AS (
    SELECT SUBSTR(CAST(@packed AS TEXT), 1, 32), SUBSTR(CAST(@packed AS TEXT), 33)
    UNION ALL
    SELECT SUBSTR(rest, 1, 32), SUBSTR(rest, 33) FROM ids WHERE rest != ''
)
SELECT k.key_id, k.application_id, k.display_prefix, k.label, k.scopes, k.created_at, k.created_by,
       k.expires_at, k.last_used_at, k.revoked_at, k.revoked_reason, k.revoked_by,
       a.name AS application_name, a.removed_at AS application_removed_at
  FROM application_keys k
  JOIN applications a ON a.application_id = k.application_id
 WHERE k.key_id IN (SELECT id FROM ids);

-- name: ListApplicationKeys :many
-- One application's keys, ended or not, those standing at @now first (not revoked,
-- not expired: at most twenty at once, so none hides behind the history of
-- rotations), then newest first, bounded.
SELECT k.key_id, k.application_id, k.display_prefix, k.label, k.scopes, k.created_at, k.created_by,
       k.expires_at, k.last_used_at, k.revoked_at, k.revoked_reason, k.revoked_by,
       a.name AS application_name, a.removed_at AS application_removed_at
  FROM application_keys k
  JOIN applications a ON a.application_id = k.application_id
 WHERE k.application_id = @application_id
 ORDER BY CASE WHEN k.revoked_at = '' AND (k.expires_at = '' OR k.expires_at > CAST(@now AS TEXT)) THEN 0 ELSE 1 END,
          k.created_at DESC, k.key_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListStandingApplicationKeysNamed :many
-- The keys not yet revoked whose id starts with @prefix or whose listed prefix is
-- @prefix, at most two, for a revoke by either.
SELECT key_id
  FROM application_keys
 WHERE revoked_at = ''
   AND (substr(key_id, 1, length(CAST(@prefix AS TEXT))) = CAST(@prefix AS TEXT)
        OR display_prefix = CAST(@prefix AS TEXT))
 ORDER BY key_id
 LIMIT 2;

-- name: RevokeApplicationKey :execrows
-- Revokes one key, once: a key already revoked keeps its first reason, and the
-- count says whether this call revoked it.
UPDATE application_keys
   SET revoked_at = CAST(@revoked_at AS TEXT), revoked_reason = CAST(@revoked_reason AS TEXT),
       revoked_by = CAST(@revoked_by AS TEXT)
 WHERE key_id = @key_id AND revoked_at = '';

-- name: RevokeApplicationKeysOf :execrows
-- Revokes every key of one application not yet revoked.
UPDATE application_keys
   SET revoked_at = CAST(@revoked_at AS TEXT), revoked_reason = CAST(@revoked_reason AS TEXT),
       revoked_by = CAST(@revoked_by AS TEXT)
 WHERE application_id = @application_id AND revoked_at = '';

-- name: TouchApplicationKey :execrows
-- Records when a key was last used, only ever later and only on a key not
-- revoked: the edge writes it at most once a minute a key.
UPDATE application_keys
   SET last_used_at = CAST(@at AS TEXT)
 WHERE key_id = @key_id AND revoked_at = '' AND last_used_at < CAST(@at AS TEXT);

-- name: ListApplicationKeysEndedSince :many
-- The keys revoked after the cursor (@since, @after_id), oldest first, bounded: the
-- edge's watch, which ends whatever requests each authorised. The cursor carries
-- the id for the reason ListEdgeSessionsEndedSince gives.
SELECT key_id, revoked_at
  FROM application_keys
 WHERE revoked_at <> '' AND revoked_at >= CAST(@since AS TEXT)
   AND NOT (revoked_at = CAST(@since AS TEXT) AND key_id <= CAST(@after_id AS TEXT))
 ORDER BY revoked_at, key_id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: DeleteApplicationKeysBefore :execrows
-- Forgets keys revoked, or expired, before @before.
DELETE FROM application_keys
 WHERE (revoked_at <> '' AND revoked_at < CAST(@before AS TEXT))
    OR (expires_at <> '' AND expires_at < CAST(@before AS TEXT));

-- name: CreateApplicationEvent :exec
-- One thing done to an application, or with what billet runs for it (#1029), in the
-- transaction that did it: what it was done to, where it was asked from, and the listed
-- prefix of the key that asked.
INSERT INTO application_events (id, at, kind, application_id, key_id, actor, detail, subject, source, key_prefix)
VALUES (@id, @at, @kind, @application_id, @key_id, @actor, @detail, @subject, @source, @key_prefix);

-- name: AddApplicationEventUse :exec
-- One more use counted in a record that stands for every use of its tuple in a minute,
-- the record made by the first, in the transaction of the use: its id is the tuple's, so
-- a second use of it adds to the first's count rather than writing a row.
INSERT INTO application_events (id, at, kind, application_id, key_id, actor, detail, subject, source, key_prefix,
                                uses)
VALUES (@id, @at, @kind, @application_id, @key_id, @actor, '', @subject, @source, @key_prefix, 1)
ON CONFLICT (id) DO UPDATE SET uses = application_events.uses + 1;

-- name: RecordApplicationKeyUses :exec
-- Keys' uses of the API counted by the edge (#1029), each added to the record of its tuple
-- and minute, whose id the tuple and minute name: a write of a minute already recorded
-- adds to its count. Up to 256 rows in one statement, packed by internal/alloc
-- packKeyUses as fixed-width records of 366 characters (the record's id, 32; its minute,
-- 30; the application's id, 32; the key's id, 32; the subject, space-padded to 160; the
-- method and status, to 16; the source, to 45; the count, 19 zero-padded digits), cut off
-- the front one at a step, each step carrying the rest (RecordJobDestinations says why).
-- The key's listed prefix is read beside it; never the key. THE SELECT'S WHERE IS
-- SQLite's: an upsert from a SELECT is parsed only after one.
WITH RECURSIVE slot (n, rec, rest) AS (
    SELECT 0, substr(CAST(@packed AS TEXT), 1, 366),
           substr(CAST(@packed AS TEXT), 367)
     WHERE 0 < CAST(@row_count AS BIGINT)
    UNION ALL
    SELECT n + 1, substr(rest, 1, 366), substr(rest, 367)
      FROM slot WHERE n + 1 < CAST(@row_count AS BIGINT)
)
INSERT INTO application_events (id, at, kind, application_id, key_id, actor, detail, subject, source, key_prefix,
                                uses)
SELECT substr(rec, 1, 32),
       substr(rec, 33, 30),
       'key_used',
       substr(rec, 63, 32),
       substr(rec, 95, 32),
       'application ' || substr(rec, 63, 32) || ' key ' || substr(rec, 95, 32),
       rtrim(substr(rec, 287, 16)),
       rtrim(substr(rec, 127, 160)),
       rtrim(substr(rec, 303, 45)),
       COALESCE((SELECT k.display_prefix FROM application_keys k WHERE k.key_id = substr(rec, 95, 32)), ''),
       CAST(substr(rec, 348, 19) AS BIGINT)
  FROM slot
 WHERE true
ON CONFLICT (id) DO UPDATE SET uses = application_events.uses + excluded.uses;

-- name: ReadApplicationKeyPrefix :one
-- The listed prefix of one key, which a record of what it did keeps beside its id so the
-- record outlives the key's own retention. Never the key.
SELECT display_prefix FROM application_keys WHERE key_id = @key_id;

-- name: ApplicationKeyEventsSince :many
-- When each of one application's events of one kind that a key of its own did after
-- since and no later than until happened, newest first, bounded: a rate's window, read
-- in the transaction that would add to it. An operator's events name no key and are not
-- among them, and an event stamped after until (a clock since stepped back) counts
-- nothing. The window is a range of application_events_application_at_idx
-- (application_id, at), so a write reads the application's records of the minute and
-- never its history: the edge bounds the records each of its keys makes in a minute.
SELECT at
  FROM application_events
 WHERE application_id = @application_id
   AND kind = @kind
   AND key_id <> ''
   AND at > CAST(@since AS TEXT)
   AND at <= CAST(@until AS TEXT)
 ORDER BY at DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListApplicationEvents :many
-- What was done to one application, newest first, bounded: never the audit's own records
-- of what was done with what billet runs for it, which the audit's export reads. THE KINDS
-- LEFT OUT ARE application.AuditEvents: those migration 125's partial index
-- application_events_shown_idx names, in its very words, which this read is served by, and each
-- kind added since by a term of its own (a test holds both to the Go set): a busy key's minutes
-- are never walked past to find them.
SELECT id, at, kind, application_id, key_id, actor, detail, subject, source, key_prefix, uses
  FROM application_events
 WHERE application_id = @application_id
   AND kind NOT IN ('key_used', 'session_started', 'session_ended', 'session_release_asked', 'context_created',
                    'context_read', 'context_written', 'context_deleted', 'live_view_minted', 'live_view_revoked',
                    'live_view_opened')
   AND kind <> 'context_egress_changed'
 ORDER BY at DESC, id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListApplicationAudit :many
-- Every application's audit's records after the place (@after_at, @after_id) in their
-- order of (at, id) and before @until, bounded: the operator's export's page. THE PLACE
-- IS THE ONE LOWER BOUND, a seek in application_events_at_idx by both its columns: a
-- range's first page is asked after (its start, ''), which every id follows, so a later
-- page never walks from the range's start, nor through the records of its place's
-- minute before it. @after_id is not cast: a cast id would give the comparison another
-- affinity than its column's, and SQLite would seek by at alone.
SELECT id, at, kind, application_id, key_id, actor, detail, subject, source, key_prefix, uses
  FROM application_events
 WHERE (at, id) > (CAST(@after_at AS TEXT), @after_id)
   AND at < CAST(@until AS TEXT)
 ORDER BY at, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListApplicationAuditOf :many
-- One application's audit's records after the place (@after_at, @after_id) in their order
-- of (at, id) and before @until, bounded: an export's page, a seek in
-- application_events_application_at_idx from its place, never a read of another
-- application's rows or a walk from the range's start.
SELECT id, at, kind, application_id, key_id, actor, detail, subject, source, key_prefix, uses
  FROM application_events
 WHERE application_id = CAST(@application_id AS TEXT)
   AND (at, id) > (CAST(@after_at AS TEXT), @after_id)
   AND at < CAST(@until AS TEXT)
 ORDER BY at, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ForgetApplicationAuditBefore :execrows
-- Forgets at most @max_rows of the audit's records from before @before, oldest first, but
-- never the record of a standing application's registration, of a standing key's making,
-- or of a standing application's latest quotas or latest allowed hosts (#1031): what the
-- application, its keys and the hosts its sessions may reach are stands on those, however
-- old. Whether a quotas' record is the latest is a seek in
-- application_events_kind_idx, never a walk of the application's rows in the writer's
-- transaction.
DELETE FROM application_events
 WHERE id IN (
    SELECT e.id
      FROM application_events e
     WHERE e.at < CAST(@before AS TEXT)
       AND NOT (e.kind = 'application_created' AND EXISTS (
                SELECT 1 FROM applications a WHERE a.application_id = e.application_id AND a.removed_at = ''))
       AND NOT (e.kind = 'key_created' AND EXISTS (
                SELECT 1 FROM application_keys k
                 WHERE k.key_id = e.key_id AND k.revoked_at = ''
                   AND (k.expires_at = '' OR k.expires_at > CAST(@now AS TEXT))))
       AND NOT (e.kind = 'quotas_changed' AND EXISTS (
                SELECT 1 FROM applications a WHERE a.application_id = e.application_id AND a.removed_at = '')
                AND NOT EXISTS (
                SELECT 1 FROM application_events q
                 WHERE q.application_id = e.application_id AND q.kind = 'quotas_changed'
                   AND (q.at, q.id) > (e.at, e.id)))
       AND NOT (e.kind = 'allowed_hosts' AND EXISTS (
                SELECT 1 FROM applications a WHERE a.application_id = e.application_id AND a.removed_at = '')
                AND NOT EXISTS (
                SELECT 1 FROM application_events h
                 WHERE h.application_id = e.application_id AND h.kind = 'allowed_hosts'
                   AND (h.at, h.id) > (e.at, e.id)))
     ORDER BY e.at, e.id
     LIMIT CAST(@max_rows AS BIGINT));

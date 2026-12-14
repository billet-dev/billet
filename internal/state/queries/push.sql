-- WEB PUSH (#519): the deployment's VAPID key, the devices people subscribed, and what the
-- controller last observed of each running workspace's agent.
--
-- A SUBSCRIPTION STANDS WHILE ITS SESSION DOES AND IS STILL ITS OWNER'S: the session not
-- ended, not past its expiry, and its GitHub person (a GitHub sign-in's subject id, an
-- issuer's linked id with its login, as the edge reads a link) the subscription's owner, so a session relinked to another account
-- stops being sent the first account's names. Whether an issuer's link counts at all is
-- the edge's configuration, not the ledger's: a read a send decides from answers the
-- session's kind and issuer, and the caller holds them to it.

-- name: ReadPushVAPIDKey :one
-- The deployment's VAPID key, sealed, and its public half.
SELECT data_key_id, sealed_private, public_key, created_at
  FROM push_vapid_keys
 WHERE id = 1;

-- name: RecordPushVAPIDKey :execrows
-- Keep the deployment's VAPID key once: a second writer keeps the first's.
INSERT INTO push_vapid_keys (id, data_key_id, sealed_private, public_key, created_at)
VALUES (1, @data_key_id, @sealed_private, @public_key, @created_at)
ON CONFLICT (id) DO NOTHING;

-- name: CountPushSubscriptions :one
-- How many devices a person holds subscribed, which the bound counts in the
-- transaction that adds one.
SELECT CAST(COUNT(*) AS BIGINT) AS held
  FROM push_subscriptions
 WHERE owner_id = @owner_id;

-- name: ReadPushSubscriptionByEndpoint :one
-- A person's subscription of one endpoint, by its hash, where one is held.
SELECT subscription_id
  FROM push_subscriptions
 WHERE owner_id = @owner_id AND endpoint_hash = @endpoint_hash;

-- name: ReadStandingPushSession :one
-- The session a subscription is being made from, where it stands at @now for the
-- GitHub person it is made for (@subject_id is that person's id as text, @linked_id
-- the same id): its kind and issuer, which the caller holds to the edge's linking.
SELECT s.kind, s.issuer
  FROM edge_sessions s
 WHERE s.session_id = @session_id
   AND s.ended_at = ''
   AND s.expires_at > CAST(@now AS TEXT)
   AND ((s.kind = 'github' AND s.subject_id = @subject_id)
        OR (s.kind = 'oidc' AND s.linked_id = @linked_id AND s.linked_login <> ''));

-- name: ListStandingPushSessions :many
-- The sessions of a person's subscriptions that stand at @now, by kind and issuer,
-- which the caller holds to the edge's linking: none that counts before one is
-- added means what was observed of their workspaces predates every device they hold.
SELECT s.kind, s.issuer
  FROM push_subscriptions p
  JOIN edge_sessions s ON s.session_id = p.session_id
 WHERE p.owner_id = @owner_id
   AND s.ended_at = ''
                  AND s.expires_at > CAST(@now AS TEXT)
                  AND ((s.kind = 'github' AND s.subject_id = CAST(p.owner_id AS TEXT))
                       OR (s.kind = 'oidc' AND s.linked_id = p.owner_id AND s.linked_login <> ''));

-- name: ResetPushNotifiedOfOwner :execrows
-- What was observed of a person's workspaces, made a baseline for the next read:
-- no run is '', and what was owed is dropped, while the last push's time stays.
UPDATE push_notified
   SET run = '', pending = ''
 WHERE workspace_id IN (SELECT w.id FROM workspaces w WHERE w.owner_id = @owner_id);

-- name: DeleteOtherOwnersPushSubscription :execrows
-- One device is one person's at a time: its endpoint subscribed by another person,
-- in a browser that switched accounts, is no longer sent to.
DELETE FROM push_subscriptions
 WHERE endpoint_hash = @endpoint_hash AND owner_id <> @owner_id;

-- name: InsertPushSubscription :exec
-- Keep a device's first subscription.
INSERT INTO push_subscriptions
    (subscription_id, owner_id, session_id, endpoint_hash, service, data_key_id, sealed, created_at)
VALUES (@subscription_id, @owner_id, @session_id, @endpoint_hash, @service, @data_key_id, @sealed, @created_at);

-- name: ReplacePushSubscription :execrows
-- Replace the subscription one device made before, by its own row: the same
-- endpoint of the same person, sealed again for that row.
UPDATE push_subscriptions
   SET session_id = @session_id, service = @service, data_key_id = @data_key_id, sealed = @sealed,
       created_at = @created_at
 WHERE subscription_id = @subscription_id AND owner_id = @owner_id AND endpoint_hash = @endpoint_hash;

-- name: ListPushSubscriptions :many
-- A person's devices, newest first, as the person sees them: never their keys.
SELECT subscription_id, service, created_at, session_id
  FROM push_subscriptions
 WHERE owner_id = @owner_id
 ORDER BY created_at DESC, subscription_id;

-- name: ListLivePushSubscriptions :many
-- A person's subscriptions that stand at @now, sealed, with their session's kind
-- and issuer.
SELECT p.subscription_id, p.data_key_id, p.sealed, s.expires_at, s.kind, s.issuer
  FROM push_subscriptions p
  JOIN edge_sessions s ON s.session_id = p.session_id
 WHERE p.owner_id = @owner_id
   AND s.ended_at = ''
                  AND s.expires_at > CAST(@now AS TEXT)
                  AND ((s.kind = 'github' AND s.subject_id = CAST(p.owner_id AS TEXT))
                       OR (s.kind = 'oidc' AND s.linked_id = p.owner_id AND s.linked_login <> ''))
 ORDER BY p.subscription_id;

-- name: PushSubscriptionStands :one
-- Whether one subscription, as it was sealed, still stands at @now: asked again
-- just before each send: its session's kind and issuer where it does.
SELECT s.kind, s.issuer
  FROM push_subscriptions p
  JOIN edge_sessions s ON s.session_id = p.session_id
 WHERE p.subscription_id = @subscription_id
   AND p.sealed = @sealed
   AND s.ended_at = ''
                  AND s.expires_at > CAST(@now AS TEXT)
                  AND ((s.kind = 'github' AND s.subject_id = CAST(p.owner_id AS TEXT))
                       OR (s.kind = 'oidc' AND s.linked_id = p.owner_id AND s.linked_login <> ''));

-- name: DeletePushSubscription :execrows
-- A person's removal of one of their devices.
DELETE FROM push_subscriptions
 WHERE owner_id = @owner_id AND subscription_id = @subscription_id;

-- name: ForgetPushSubscription :execrows
-- A subscription its push service said is gone (404 or 410), as it was sealed
-- when it was sent to: one the same device replaced since is not the one gone.
DELETE FROM push_subscriptions
 WHERE subscription_id = @subscription_id AND sealed = @sealed;

-- name: DeletePushSubscriptionsOfSession :execrows
-- The subscriptions one session made, at its sign-out or revocation.
DELETE FROM push_subscriptions
 WHERE session_id = @session_id;

-- name: DeletePushSubscriptionsOfEndedSessions :execrows
-- The subscriptions of sessions that have ended, in the write that ended them.
DELETE FROM push_subscriptions
 WHERE session_id IN (SELECT s.session_id FROM edge_sessions s WHERE s.ended_at <> '');

-- name: DeleteStalePushSubscriptions :execrows
-- The subscriptions that no longer stand at @now.
DELETE FROM push_subscriptions
 WHERE NOT EXISTS (SELECT 1 FROM edge_sessions s, push_subscriptions p
                    WHERE p.subscription_id = push_subscriptions.subscription_id
                      AND s.session_id = p.session_id
                      AND s.ended_at = ''
                  AND s.expires_at > CAST(@now AS TEXT)
                  AND ((s.kind = 'github' AND s.subject_id = CAST(p.owner_id AS TEXT))
                       OR (s.kind = 'oidc' AND s.linked_id = p.owner_id AND s.linked_login <> '')));

-- name: ListPushWorkspaces :many
-- The running workspaces whose owner holds a subscription that stands: what the
-- notifier reads the agents of, at most @max_rows of them by id after
-- @after_id, so a pass resumes where the last stopped.
SELECT w.id, w.owner_id, w.name, w.current_compute
  FROM workspaces w
 WHERE w.state = 'running'
   AND w.current_compute <> ''
   AND w.owner_id > 0
   AND w.id > CAST(@after_id AS TEXT)
   AND EXISTS (SELECT 1 FROM push_subscriptions p
                 JOIN edge_sessions s ON s.session_id = p.session_id
                WHERE p.owner_id = w.owner_id
                  AND s.ended_at = ''
                  AND s.expires_at > CAST(@now AS TEXT)
                  AND ((s.kind = 'github' AND s.subject_id = CAST(p.owner_id AS TEXT))
                       OR (s.kind = 'oidc' AND s.linked_id = p.owner_id AND s.linked_login <> '')))
 ORDER BY w.id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ReadPushNotified :one
-- What the notifier last observed of one workspace's agent.
SELECT workspace_id, compute_id, run, observed, pending, pushed_at
  FROM push_notified
 WHERE workspace_id = @workspace_id;

-- name: RecordPushNotified :execrows
-- What the notifier observed of one workspace's agent now, and whether it pushed,
-- kept only while the workspace still runs on the compute it was read on: an
-- answer from a compute since stopped or replaced is nobody's.
INSERT INTO push_notified (workspace_id, compute_id, run, observed, pending, pushed_at)
SELECT @workspace_id, @compute_id, @run, @observed, @pending, @pushed_at
 WHERE EXISTS (SELECT 1 FROM workspaces w
                WHERE w.id = CAST(@workspace_id AS TEXT) AND w.state = 'running'
                  AND w.current_compute = CAST(@compute_id AS TEXT))
ON CONFLICT (workspace_id) DO UPDATE
   SET compute_id = excluded.compute_id, run = excluded.run, observed = excluded.observed,
       pending = excluded.pending, pushed_at = excluded.pushed_at;

-- name: DeleteStalePushNotified :execrows
-- What the notifier observed of workspaces no longer running, or whose owner no
-- longer holds a subscription that stands at @now: a device subscribed again
-- starts from a fresh look, never from what was seen before it.
DELETE FROM push_notified
 WHERE NOT EXISTS (SELECT 1 FROM workspaces w
                    WHERE w.id = push_notified.workspace_id AND w.state = 'running'
                      AND EXISTS (SELECT 1 FROM push_subscriptions p
                                    JOIN edge_sessions s ON s.session_id = p.session_id
                                   WHERE p.owner_id = w.owner_id
                                     AND s.ended_at = ''
                  AND s.expires_at > CAST(@now AS TEXT)
                  AND ((s.kind = 'github' AND s.subject_id = CAST(p.owner_id AS TEXT))
                       OR (s.kind = 'oidc' AND s.linked_id = p.owner_id AND s.linked_login <> ''))));

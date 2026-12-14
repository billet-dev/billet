-- WEB PUSH (#519): the deployment's VAPID key, the devices people subscribed, and what the
-- controller last observed of each running workspace's agent.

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

-- name: RecordPushSubscription :exec
-- Keep a device's subscription, or replace the one the same device made before:
-- one endpoint is one row of its person's.
INSERT INTO push_subscriptions
    (subscription_id, owner_id, session_id, endpoint_hash, service, data_key_id, sealed, created_at)
VALUES (@subscription_id, @owner_id, @session_id, @endpoint_hash, @service, @data_key_id, @sealed, @created_at)
ON CONFLICT (owner_id, endpoint_hash) DO UPDATE
   SET session_id = excluded.session_id, service = excluded.service, data_key_id = excluded.data_key_id,
       sealed = excluded.sealed, created_at = excluded.created_at;

-- name: ListPushSubscriptions :many
-- A person's devices, newest first, as the person sees them: never their keys.
SELECT subscription_id, service, created_at, session_id
  FROM push_subscriptions
 WHERE owner_id = @owner_id
 ORDER BY created_at DESC, subscription_id;

-- name: ListLivePushSubscriptions :many
-- A person's subscriptions sealed, those whose session still stands alone: not
-- ended, and not past its expiry at @now.
SELECT p.subscription_id, p.data_key_id, p.sealed
  FROM push_subscriptions p
  JOIN edge_sessions s ON s.session_id = p.session_id
 WHERE p.owner_id = @owner_id
   AND s.ended_at = ''
   AND s.expires_at > CAST(@now AS TEXT)
 ORDER BY p.subscription_id;

-- name: DeletePushSubscription :execrows
-- A person's removal of one of their devices.
DELETE FROM push_subscriptions
 WHERE owner_id = @owner_id AND subscription_id = @subscription_id;

-- name: ForgetPushSubscription :execrows
-- A subscription its push service said is gone (404 or 410).
DELETE FROM push_subscriptions
 WHERE subscription_id = @subscription_id;

-- name: DeletePushSubscriptionsOfSession :execrows
-- The subscriptions one session made, at its sign-out or revocation.
DELETE FROM push_subscriptions
 WHERE session_id = @session_id;

-- name: DeleteStalePushSubscriptions :execrows
-- The subscriptions whose session no longer stands: ended, past its expiry at
-- @now, or gone.
DELETE FROM push_subscriptions
 WHERE NOT EXISTS (SELECT 1 FROM edge_sessions s
                    WHERE s.session_id = push_subscriptions.session_id
                      AND s.ended_at = ''
                      AND s.expires_at > CAST(@now AS TEXT));

-- name: ListPushWorkspaces :many
-- The running workspaces whose owner holds a subscription whose session stands:
-- what the notifier reads the agents of, at most @max_rows of them by id.
SELECT w.id, w.owner_id, w.name, w.current_compute
  FROM workspaces w
 WHERE w.state = 'running'
   AND w.current_compute <> ''
   AND w.owner_id > 0
   AND EXISTS (SELECT 1 FROM push_subscriptions p
                 JOIN edge_sessions s ON s.session_id = p.session_id
                WHERE p.owner_id = w.owner_id
                  AND s.ended_at = ''
                  AND s.expires_at > CAST(@now AS TEXT))
 ORDER BY w.id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ReadPushNotified :one
-- What the notifier last observed of one workspace's agent.
SELECT workspace_id, compute_id, observed, pending, pushed_at
  FROM push_notified
 WHERE workspace_id = @workspace_id;

-- name: RecordPushNotified :exec
-- What the notifier observed of one workspace's agent now, and whether it pushed.
INSERT INTO push_notified (workspace_id, compute_id, observed, pending, pushed_at)
VALUES (@workspace_id, @compute_id, @observed, @pending, @pushed_at)
ON CONFLICT (workspace_id) DO UPDATE
   SET compute_id = excluded.compute_id, observed = excluded.observed, pending = excluded.pending,
       pushed_at = excluded.pushed_at;

-- name: DeleteStalePushNotified :execrows
-- What the notifier observed of workspaces no longer running.
DELETE FROM push_notified
 WHERE NOT EXISTS (SELECT 1 FROM workspaces w
                    WHERE w.id = push_notified.workspace_id AND w.state = 'running');

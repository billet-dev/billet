-- migration 159: web_push
--
-- WEB PUSH TO A PERSON'S DEVICES WHEN THEIR WORKSPACE'S AGENT FINISHES OR WAITS FOR THEM (#519).
--
-- push_vapid_keys holds the deployment's one VAPID key, what push services know its messages by:
-- its private scalar sealed under the deployment's own data key in the push domain (never in the
-- clear), and its public half, which every page subscribes with. Made once, by the controller, the
-- first writer winning; a new key would make every subscription unusable, so nothing replaces it
-- but an operator's rotation.
--
-- push_subscriptions are the devices a person subscribed, by GitHub's id for them: each one's
-- endpoint and keys sealed together under the person's own data key in the push domain, a hash of
-- the endpoint so one device subscribing again replaces its own row rather than adding one, the
-- closed word for its push service, and the session that made it. A subscription is sent to only
-- while that session stands, so a sign-out, a revocation or an expiry ends it, and the controller
-- removes it then, as it does on a push service's word that it is gone.
--
-- push_notified is what the controller last observed of each running workspace's agent, on which
-- compute and by which run of the notifier, and when it last pushed about it, so a transition is
-- pushed once whichever controller sees it, an agent already finished when first seen (by a new
-- compute, a new run or a device subscribed again) pushes nothing, and a workspace is pushed about
-- at most once a minute: pending is the state owed once the minute has passed.
--
-- None references another table: an archive restored from before this migration drops them
-- alone.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE push_vapid_keys (
    id INTEGER PRIMARY KEY NOT NULL CHECK (id = 1),
    data_key_id TEXT NOT NULL,
    sealed_private TEXT NOT NULL,
    public_key TEXT NOT NULL,
    created_at TEXT NOT NULL
) STRICT
-- +billet:end

-- +billet:statement
CREATE TABLE push_subscriptions (
    subscription_id TEXT PRIMARY KEY NOT NULL,
    owner_id INTEGER NOT NULL CHECK (owner_id > 0),
    session_id TEXT NOT NULL,
    endpoint_hash TEXT NOT NULL,
    service TEXT NOT NULL,
    data_key_id TEXT NOT NULL,
    sealed TEXT NOT NULL,
    created_at TEXT NOT NULL,
    UNIQUE (owner_id, endpoint_hash)
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX push_subscriptions_session ON push_subscriptions (session_id)
-- +billet:end

-- +billet:statement
CREATE INDEX push_subscriptions_endpoint ON push_subscriptions (endpoint_hash)
-- +billet:end

-- +billet:statement
CREATE TABLE push_notified (
    workspace_id TEXT PRIMARY KEY NOT NULL,
    compute_id TEXT NOT NULL,
    run TEXT NOT NULL DEFAULT '',
    observed TEXT NOT NULL,
    pending TEXT NOT NULL DEFAULT '',
    pushed_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

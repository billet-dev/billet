-- migration 159: web_push (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the tables are for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE push_vapid_keys (
    id bigint PRIMARY KEY NOT NULL CHECK (id = 1),
    data_key_id text NOT NULL,
    sealed_private text NOT NULL,
    public_key text NOT NULL,
    created_at text NOT NULL
);
-- +billet:end

-- +billet:statement
CREATE TABLE push_subscriptions (
    subscription_id text PRIMARY KEY NOT NULL,
    owner_id bigint NOT NULL CHECK (owner_id > 0),
    session_id text NOT NULL,
    endpoint_hash text NOT NULL,
    service text NOT NULL,
    data_key_id text NOT NULL,
    sealed text NOT NULL,
    created_at text NOT NULL,
    UNIQUE (owner_id, endpoint_hash)
);
-- +billet:end

-- +billet:statement
CREATE INDEX push_subscriptions_session ON push_subscriptions (session_id);
-- +billet:end

-- +billet:statement
CREATE INDEX push_subscriptions_endpoint ON push_subscriptions (endpoint_hash);
-- +billet:end

-- +billet:statement
CREATE TABLE push_notified (
    workspace_id text PRIMARY KEY NOT NULL,
    compute_id text NOT NULL,
    run text NOT NULL DEFAULT '',
    observed text NOT NULL,
    pending text NOT NULL DEFAULT '',
    pushed_at text NOT NULL DEFAULT ''
);
-- +billet:end

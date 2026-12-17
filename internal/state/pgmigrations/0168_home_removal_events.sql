-- migration 168: home_removal_events
--
-- The twin of internal/state/migrations/0168_home_removal_events.sql; the reasoning is there.

-- +billet:statement
CREATE TABLE home_removal_events (
    id text PRIMARY KEY NOT NULL,
    at text NOT NULL,
    removal_id text NOT NULL CHECK (length(removal_id) > 0),
    org_id bigint NOT NULL CHECK (org_id > 0),
    user_id bigint NOT NULL CHECK (user_id > 0),
    kind text NOT NULL CHECK (kind IN ('requested', 'carried_out', 'abandoned')),
    actor_kind text NOT NULL CHECK (actor_kind IN ('owner', 'operator')),
    actor_id bigint NOT NULL CHECK (actor_id >= 0),
    actor text NOT NULL DEFAULT '',
    detail text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE INDEX home_removal_events_owner_idx ON home_removal_events(org_id, user_id, at);
-- +billet:end

-- +billet:statement
CREATE INDEX home_removal_events_at_idx ON home_removal_events(at);
-- +billet:end

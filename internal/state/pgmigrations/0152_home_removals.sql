-- migration 152: home_removals (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the table is for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE home_removals (
    id text PRIMARY KEY NOT NULL CHECK (length(id) > 0),
    org_id bigint NOT NULL CHECK (org_id > 0),
    user_id bigint NOT NULL CHECK (user_id > 0),
    backend text NOT NULL CHECK (backend IN ('cephfs', 'efs')),
    place text NOT NULL CHECK (length(place) > 0 AND length(place) <= 512),
    requested_by text NOT NULL CHECK (length(requested_by) > 0 AND length(requested_by) <= 256),
    requested_at text NOT NULL,
    state text NOT NULL CHECK (state IN ('removing', 'removed', 'abandoned')),
    detail text NOT NULL DEFAULT '' CHECK (length(detail) <= 512),
    finished_at text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX home_removals_open_idx ON home_removals(org_id, user_id) WHERE state = 'removing';
-- +billet:end

-- +billet:statement
CREATE INDEX home_removals_owner_idx ON home_removals(org_id, user_id, requested_at);
-- +billet:end

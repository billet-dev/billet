-- migration 154: browser_session_hosts (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the tables are for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE application_host_recording (
    application_id text PRIMARY KEY NOT NULL,
    until text NOT NULL,
    set_by text NOT NULL,
    set_at text NOT NULL
);
-- +billet:end

-- +billet:statement
CREATE TABLE browser_session_host_records (
    session_id text PRIMARY KEY NOT NULL,
    application_id text NOT NULL,
    state text NOT NULL DEFAULT '',
    reason text NOT NULL DEFAULT '',
    not_hostnames bigint NOT NULL DEFAULT 0 CHECK (not_hostnames >= 0),
    dropped bigint NOT NULL DEFAULT 0 CHECK (dropped >= 0),
    created_at text NOT NULL,
    read_at text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE INDEX browser_session_host_records_application_idx
    ON browser_session_host_records(application_id, created_at);
-- +billet:end

-- +billet:statement
CREATE TABLE browser_session_hosts (
    session_id text NOT NULL,
    host text NOT NULL,
    requests bigint NOT NULL CHECK (requests > 0),
    answered bigint NOT NULL CHECK (answered IN (0, 1)),
    PRIMARY KEY (session_id, host)
);
-- +billet:end

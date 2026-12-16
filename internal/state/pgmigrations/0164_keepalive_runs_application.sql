-- migration 164: keepalive_runs_application (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the index is for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE INDEX browser_keepalive_runs_application_started_idx
    ON browser_keepalive_runs(application_id, created_at, id) WHERE session_id <> '';
-- +billet:end

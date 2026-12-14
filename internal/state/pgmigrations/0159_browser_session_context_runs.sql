-- migration 159: browser_session_context_runs (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the index is for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE INDEX browser_sessions_context_runs_idx ON browser_sessions(context_id, created_at, id);
-- +billet:end

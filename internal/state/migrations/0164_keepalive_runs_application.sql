-- migration 164: keepalive_runs_application
--
-- AN APPLICATION'S KEEP-ALIVE RUNS IN THEIR ORDER (#1565). The re-login report reads one
-- application's keep-alive runs that started a session, oldest first, a page at a time by
-- (created_at, id). browser_keepalive_runs held no index on application_id, so each page walked
-- every application's runs from its cursor through browser_keepalive_runs_started_idx and dropped
-- the rest, costing one application's report the whole deployment's 30 days. This index serves the
-- read by the application's equality, the keyset's range and its order together.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE INDEX browser_keepalive_runs_application_started_idx
    ON browser_keepalive_runs(application_id, created_at, id) WHERE session_id <> ''
-- +billet:end

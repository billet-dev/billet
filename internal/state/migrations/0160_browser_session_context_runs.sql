-- migration 160: browser_session_context_runs
--
-- A CONTEXT'S RUNS, READ IN ITS OWN ORDER (#1565). A context's runs are every session started
-- from it, newest first, ended ones among them (ListBrowserContextRuns), paged by (created_at,
-- id). The one index on a session's context (browser_sessions_context_idx, migration 102) holds
-- its open sessions alone, so a page of a context's runs read every session its application
-- ever started, newest first, until it found enough of the context's; and sessions are never
-- deleted, so that grew without end. This index is the context's sessions in the page's order,
-- every one.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE INDEX browser_sessions_context_runs_idx ON browser_sessions(context_id, created_at, id)
-- +billet:end

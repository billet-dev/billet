-- migration 154: browser_session_hosts
--
-- THE HOSTNAMES A BROWSER SESSION'S REQUESTS NAMED, RECORDED FOR ITS APPLICATION'S OPERATOR
-- (#1587), so a list of allowed hosts can be written from what a flow loaded rather than found
-- by failing.
--
-- application_host_recording is the operator's window: an application whose row's until is
-- later than the time a session is recorded has that session record its hosts. One row an
-- application, written by `billet applications record-hosts` (at most 24 hours ahead, held in
-- Go) and removed by its --off or the application's removal, each in the transaction that
-- records the change in the application's audit.
--
-- browser_session_host_records is a recording session's record, made in the transaction that
-- records the session, so whether a session records is decided once and never changes. Its
-- state is '' until the controller asks the session's browser, 'asked' once it has (so a
-- controller started again never asks a stopped browser), then 'recorded' or 'unrecorded' with
-- a closed reason; what the guest said is the guest's word, and decides nothing.
-- browser_session_hosts are a recorded session's hosts, each a DNS name the allowed-host
-- grammar admits, at most 256 a session; a name that grammar refuses is counted in
-- not_hostnames, never kept.
--
-- Both are forgotten seven days after their session ends, by the controller's hourly retention,
-- since they record what a person browsed. Neither references another table: an archive
-- restored from before this migration drops them alone.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE application_host_recording (
    application_id TEXT PRIMARY KEY NOT NULL,
    until TEXT NOT NULL,
    set_by TEXT NOT NULL,
    set_at TEXT NOT NULL
) STRICT
-- +billet:end

-- +billet:statement
CREATE TABLE browser_session_host_records (
    session_id TEXT PRIMARY KEY NOT NULL,
    application_id TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '',
    not_hostnames INTEGER NOT NULL DEFAULT 0 CHECK (not_hostnames >= 0),
    dropped INTEGER NOT NULL DEFAULT 0 CHECK (dropped >= 0),
    created_at TEXT NOT NULL,
    read_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX browser_session_host_records_application_idx
    ON browser_session_host_records(application_id, created_at)
-- +billet:end

-- +billet:statement
CREATE TABLE browser_session_hosts (
    session_id TEXT NOT NULL,
    host TEXT NOT NULL,
    requests INTEGER NOT NULL CHECK (requests > 0),
    answered INTEGER NOT NULL CHECK (answered IN (0, 1)),
    PRIMARY KEY (session_id, host)
) STRICT
-- +billet:end

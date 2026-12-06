-- migration 128: browser_allowed_hosts
--
-- THE ONLY HOSTS A BROWSER SESSION MAY REACH (#1031, ADR-057). An application's operator
-- may name the hosts its sessions reach; a context, and a session, may name a narrower
-- list, never a wider one. Each list is exact DNS names, space-separated and sorted, closed
-- in Go (application.ParseAllowedHosts) rather than by a CHECK, for the reason migration 35
-- gives. Empty, the default and every row's before this migration, is no list: a session
-- with none reaches every public destination, as every session did.
--
-- applications.allowed_hosts is the operator's, set by `billet applications allowed-hosts`
-- and recorded as an application_events row in the same transaction.
-- browser_contexts.allowed_hosts is the context's own, written when it is created and
-- never changed. browser_sessions.allowed_hosts is the one list the session runs under,
-- decided where the session is recorded from its application's and its context's lists as
-- they were then (application.SessionAllowedHosts) and never changed, so every start of it
-- sends the same list and a list narrowed later never widens a session already made.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE applications ADD COLUMN allowed_hosts TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE browser_contexts ADD COLUMN allowed_hosts TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE browser_sessions ADD COLUMN allowed_hosts TEXT NOT NULL DEFAULT ''
-- +billet:end

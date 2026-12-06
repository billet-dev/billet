-- migration 128: browser_allowed_hosts
--
-- The twin of internal/state/migrations/0128_browser_allowed_hosts.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE applications ADD COLUMN allowed_hosts text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE browser_contexts ADD COLUMN allowed_hosts text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE browser_sessions ADD COLUMN allowed_hosts text NOT NULL DEFAULT '';
-- +billet:end

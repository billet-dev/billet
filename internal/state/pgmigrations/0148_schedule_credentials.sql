-- migration 148: schedule_credentials, for PostgreSQL
--
-- The twin of migrations/0148_schedule_credentials.sql.
--
-- It carries that file's statements with SQLite's spellings translated and
-- nothing else changed, so the two read side by side. The reasoning lives
-- there rather than being duplicated here.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every PostgreSQL ledger that applied this migration
-- refuses to open.

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN made_by_credential text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN changed_by_credential text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN paused_by_revocation text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN paused_by_revocation_at text NOT NULL DEFAULT '';
-- +billet:end

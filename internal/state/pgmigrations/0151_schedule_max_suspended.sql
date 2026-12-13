-- migration 151: schedule_max_suspended, for PostgreSQL
--
-- The twin of migrations/0151_schedule_max_suspended.sql.
--
-- It carries that file's statements with SQLite's spellings translated and
-- nothing else changed, so the two read side by side. The reasoning lives
-- there rather than being duplicated here.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every PostgreSQL ledger that applied this migration
-- refuses to open.

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN max_suspended bigint NOT NULL DEFAULT 2 CHECK (max_suspended >= 1);
-- +billet:end

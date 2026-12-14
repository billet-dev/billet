-- migration 150: schedule_run_start_commit, for PostgreSQL
--
-- The twin of migrations/0150_schedule_run_start_commit.sql.
--
-- It carries that file's statements with SQLite's spellings translated and
-- nothing else changed, so the two read side by side. The reasoning lives
-- there rather than being duplicated here.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every PostgreSQL ledger that applied this migration
-- refuses to open.

-- +billet:statement
ALTER TABLE workspace_schedule_runs ADD COLUMN start_commit text NOT NULL DEFAULT '';
-- +billet:end

-- migration 155: job_scope_ids, for PostgreSQL
--
-- The twin of migrations/0155_job_scope_ids.sql.
--
-- It carries that file's statements with SQLite's spellings translated and
-- nothing else changed, so the two read side by side. The reasoning lives
-- there rather than being duplicated here.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every PostgreSQL ledger that applied this migration
-- refuses to open.

-- +billet:statement
CREATE INDEX job_history_owner_started ON job_history (owner_id, started_at, lease_id) WHERE owner_id > 0;
-- +billet:end

-- +billet:statement
CREATE INDEX job_history_repository_started ON job_history (repository_id, started_at, lease_id) WHERE repository_id > 0;
-- +billet:end

-- +billet:statement
CREATE INDEX job_history_owner_queued ON job_history (owner_id, queued_at, lease_id) WHERE owner_id > 0;
-- +billet:end

-- +billet:statement
CREATE INDEX job_history_repository_queued ON job_history (repository_id, queued_at, lease_id) WHERE repository_id > 0;
-- +billet:end

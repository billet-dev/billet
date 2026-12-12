-- migration 147: job_repository_ids, for PostgreSQL
--
-- The twin of migrations/0147_job_repository_ids.sql.
--
-- It carries that file's statements with SQLite's spellings translated and
-- nothing else changed, so the two read side by side. The reasoning lives
-- there rather than being duplicated here.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every PostgreSQL ledger that applied this migration
-- refuses to open.

-- +billet:statement
ALTER TABLE job_history ADD COLUMN repository_id bigint NOT NULL DEFAULT 0 CHECK (repository_id >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE job_history ADD COLUMN owner_id bigint NOT NULL DEFAULT 0 CHECK (owner_id >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE job_history ADD COLUMN repository_run_id bigint NOT NULL DEFAULT 0 CHECK (repository_run_id >= 0);
-- +billet:end

-- +billet:statement
CREATE INDEX job_history_repository_run ON job_history (repository_id, github_run_id, queued_at, lease_id);
-- +billet:end

-- +billet:statement
CREATE INDEX job_history_repository_unproved ON job_history (queued_at, lease_id) WHERE repository_run_id <> (CASE WHEN github_run_id > 0 THEN github_run_id WHEN started_at IS NULL AND finished_at IS NULL AND result = '' THEN run_id ELSE 0 END) AND (CASE WHEN github_run_id > 0 THEN github_run_id WHEN started_at IS NULL AND finished_at IS NULL AND result = '' THEN run_id ELSE 0 END) > 0 AND COALESCE(repo, '') <> '';
-- +billet:end

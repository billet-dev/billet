-- migration 149: job_scope_ids
--
-- A PERSON'S OWN JOBS ARE READ BY GITHUB'S IDS AS WELL AS BY NAME (#519). When the
-- shared read of a window is cut, the statistics and the counts read a person's
-- own jobs apart, by the owners and repositories their grant names; a repository
-- renamed since its jobs ran recorded them under its old name, which a read by
-- name never finds. These indexes serve the same reads by the owner's and the
-- repository's ids, by a job's start and by its assignment, each partial over a
-- recorded id, so a job whose ids were never read is in none of them.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE INDEX job_history_owner_started ON job_history (owner_id, started_at, lease_id) WHERE owner_id > 0
-- +billet:end

-- +billet:statement
CREATE INDEX job_history_repository_started ON job_history (repository_id, started_at, lease_id) WHERE repository_id > 0
-- +billet:end

-- +billet:statement
CREATE INDEX job_history_owner_queued ON job_history (owner_id, queued_at, lease_id) WHERE owner_id > 0
-- +billet:end

-- +billet:statement
CREATE INDEX job_history_repository_queued ON job_history (repository_id, queued_at, lease_id) WHERE repository_id > 0
-- +billet:end

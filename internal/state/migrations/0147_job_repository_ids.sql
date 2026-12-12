-- migration 147: job_repository_ids
--
-- A JOB IS BOUND TO GITHUB'S IDS FOR ITS REPOSITORY AND THAT REPOSITORY'S OWNER,
-- WHICH NEVER CHANGE AND ARE NEVER GIVEN TO ANOTHER (#519). A job's history was
-- shown to whoever GitHub says may see the repository named owner/name, and a
-- name is given to another repository once its holder is renamed or deleted, so
-- a reader of the new holder would be shown the old one's jobs. The ids are
-- recorded here; the routes that show a job admit by them in a later change.
--
-- repository_id and owner_id are read from GitHub's record of the job's run,
-- asked by the run's id under the job's recorded owner/name: a name now held by
-- another repository answers not found, which leaves them unrecorded, and
-- nothing is taken from a lookup of the name. repository_run_id is the run they
-- were read from, so a row whose run changes after the read (a pooled runner
-- given another run's job when it starts) is unproved again until its own run
-- is read. Zero is unrecorded in all three, and an unrecorded id is never one a
-- reader is admitted by.
--
-- The first index serves a run's page by its repository's id and run, and a
-- reader's jobs by their repository's id, and holds only rows with a recorded
-- repository id (a query states repository_id > 0 to be planned through it, and
-- checks a row's run binding apart), so it is built empty. The second holds the rows whose ids
-- are not proved for the run they name, which the proof's sweep reads every few
-- seconds, so a sweep with nothing to prove walks nothing: its predicate is the
-- sweep's query's terms in their very words, and holds only a row the sweep can
-- read: one with a repository and a run. A row's run is its positive
-- github_run_id alone, the run GitHub said its job started in (or, for a launch
-- that started nothing, the run it was bought for); a completion contributes no
-- run, since a pooled runner's assignment may not be the job it ran.
--
-- NOTHING IS WRITTEN TO A ROW HERE, but each ADD COLUMN reads the history once:
-- job_history carries CHECK constraints, so SQLite checks every row on each.
-- Measured on billet-testenv on 2026-12-12 through state.Open: 10.8 s more than a
-- no-op migration's open for a million narrow rows, so a ledger reaches the 30 s
-- startup budget at about 2.5 million rows; and 5.7 s in all for 209,287 rows
-- padded until job_history alone was about a gibibyte, the size of the whole
-- reference ledger that day (209,287 rows, 1.18 GiB).
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE job_history ADD COLUMN repository_id INTEGER NOT NULL DEFAULT 0 CHECK (repository_id >= 0)
-- +billet:end

-- +billet:statement
ALTER TABLE job_history ADD COLUMN owner_id INTEGER NOT NULL DEFAULT 0 CHECK (owner_id >= 0)
-- +billet:end

-- +billet:statement
ALTER TABLE job_history ADD COLUMN repository_run_id INTEGER NOT NULL DEFAULT 0 CHECK (repository_run_id >= 0)
-- +billet:end

-- +billet:statement
CREATE INDEX job_history_repository_run ON job_history (repository_id, github_run_id, queued_at, lease_id) WHERE repository_id > 0
-- +billet:end

-- +billet:statement
CREATE INDEX job_history_repository_unproved ON job_history (queued_at, lease_id) WHERE repository_run_id <> github_run_id AND github_run_id > 0 AND COALESCE(repo, '') <> ''
-- +billet:end

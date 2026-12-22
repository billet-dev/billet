-- The jobs a list shows: the control plane's API (ADR-035) pages through them,
-- newest first.

-- name: ListRunJobSummaries :many
-- The jobs that started in one of GitHub's workflow runs, as the list shows each
-- (#519): its every attempt's, oldest assignment first, at most @max_rows.
--
-- ONLY THE RUN A JOB STARTED IN, github_run_id with a start recorded, never
-- run_id, the run its lease was assigned: a pooled runner bought for one
-- repository's run may run another repository's job, and its assignment is not
-- that job's; and a launch that failed writes its assigned run into
-- github_run_id with no start, a job GitHub gives another runner. A job still
-- waiting is in no run here.
--
-- EVERY REPOSITORY'S ROWS OF THE RUN, which GitHub numbers once across every
-- repository, so its rows are its own jobs; the caller admits each by GitHub's ids
-- proved for it (#519) and compares the repository asked for in Go, and a row a
-- name now held by another repository recorded is never read as that one's.
--
-- A RUN'S ROWS ARE ITS JOBS, bounded by what GitHub runs in one workflow, so the
-- sort after the run's index is of those alone.
SELECT h.lease_id, h.tier, COALESCE(h.node, '') AS node, COALESCE(h.repo, '') AS repo,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id,
       h.workflow_ref, h.job_name, h.github_run_id, h.run_attempt, h.head_sha, h.head_branch, h.result,
       COALESCE(h.conclusion, '') AS conclusion, h.disruption, h.queued_at,
       COALESCE(h.assigned_at, '') AS assigned_at, COALESCE(h.started_at, '') AS started_at,
       COALESCE(h.finished_at, '') AS finished_at, h.result_at, h.github_queued_at, h.github_started_at, h.vcpu, h.memory,
       h.image_cache, h.actions_cache, h.sticky_cache, h.git_cache, h.bazel_cache, h.go_cache,
       h.npm_cache,
       CAST(CASE WHEN u.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS has_usage,
       COALESCE(u.unmeasured, '') AS unmeasured,
       CAST(COALESCE(u.window_ms, 0) AS BIGINT) AS window_ms,
       CAST(COALESCE(u.cpu_user_us, 0) AS BIGINT) AS cpu_user_us,
       CAST(COALESCE(u.cpu_system_us, 0) AS BIGINT) AS cpu_system_us,
       CAST(COALESCE(u.memory_peak_bytes, 0) AS BIGINT) AS memory_peak_bytes,
       CAST(COALESCE(u.energy_active_uj, 0) AS BIGINT) AS energy_active_uj,
       CAST(COALESCE(u.energy_idle_uj, 0) AS BIGINT) AS energy_idle_uj,
       COALESCE(u.energy_source, '') AS energy_source,
       h.instance_type
  FROM job_history h
  LEFT JOIN job_usage u ON u.lease_id = h.lease_id
 WHERE h.github_run_id = @run_id AND h.started_at IS NOT NULL
 ORDER BY h.queued_at, h.lease_id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListJobSummaries :many
-- One page of the jobs billet was assigned in [@since, @until), newest
-- assignment first, at or before @upto and after the cursor (@after_queued_at,
-- @after_lease), the last row of the page before. The first page passes @until
-- as @upto and an empty cursor, which no row's queued_at equals.
--
-- WINDOWED AND ORDERED ON queued_at, billet's clock when the job was assigned,
-- which every row has (NOT NULL since migration 4), so a job still queued at
-- GitHub's end or still running is listed too. lease_id breaks ties, so a page
-- boundary between two rows assigned in the same instant neither repeats nor
-- skips one. THE CURSOR IS A RANGE, NOT AN OR: queued_at <= @upto bounds the
-- scan of job_history_queued_idx from the cursor down, and the NOT drops what
-- the page before already held at the cursor's own instant, so a deep page does
-- not rescan every row above it.
--
-- ONLY THE TIER IS FILTERED HERE, being billet's own name. A repository or a
-- workflow is GitHub's, compared without case, which a portable statement cannot
-- do without the PostgreSQL server's locale deciding what lower case is; the
-- caller compares those in Go, row by row, as it decides who may see each row.
--
-- THE RUN IS THE ONE THAT STARTED (github_run_id), never run_id, the run the
-- lease was assigned: for a pooled lease that can be another repository's job,
-- and this list is read by people authorised for one repository at a time.
--
-- github_queued_at IS GITHUB'S CLOCK, the start of a job's wait as alloc's
-- JobWait counts it, empty until the queue-time sweep records it.
--
-- has_usage SAYS WHETHER A REPORT EXISTS, as ListJobFacts' does: a zero here is
-- both a report that measured zero and no report at all.
--
-- head_sha AND head_branch ARE GITHUB'S RECORD of the run that started, empty
-- until the queue-time sweep reads it.
--
-- THE ENERGY IS THE REPORT'S, its source beside it, and instance_type the shape a
-- bought lease ran on, which an estimate is made from where no host measured.
SELECT h.lease_id, h.tier, COALESCE(h.node, '') AS node, COALESCE(h.repo, '') AS repo,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id,
       h.workflow_ref, h.job_name, h.github_run_id, h.run_attempt, h.head_sha, h.head_branch, h.result,
       COALESCE(h.conclusion, '') AS conclusion, h.disruption, h.queued_at,
       COALESCE(h.assigned_at, '') AS assigned_at, COALESCE(h.started_at, '') AS started_at,
       COALESCE(h.finished_at, '') AS finished_at, h.result_at, h.github_queued_at, h.github_started_at, h.vcpu, h.memory,
       h.image_cache, h.actions_cache, h.sticky_cache, h.git_cache, h.bazel_cache, h.go_cache,
       h.npm_cache,
       CAST(CASE WHEN u.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS has_usage,
       COALESCE(u.unmeasured, '') AS unmeasured,
       CAST(COALESCE(u.window_ms, 0) AS BIGINT) AS window_ms,
       CAST(COALESCE(u.cpu_user_us, 0) AS BIGINT) AS cpu_user_us,
       CAST(COALESCE(u.cpu_system_us, 0) AS BIGINT) AS cpu_system_us,
       CAST(COALESCE(u.memory_peak_bytes, 0) AS BIGINT) AS memory_peak_bytes,
       CAST(COALESCE(u.energy_active_uj, 0) AS BIGINT) AS energy_active_uj,
       CAST(COALESCE(u.energy_idle_uj, 0) AS BIGINT) AS energy_idle_uj,
       COALESCE(u.energy_source, '') AS energy_source,
       h.instance_type
  FROM job_history h
  LEFT JOIN job_usage u ON u.lease_id = h.lease_id
 WHERE h.queued_at >= CAST(@since AS TEXT)
   AND h.queued_at < CAST(@until AS TEXT)
   AND h.queued_at <= CAST(@upto AS TEXT)
   AND NOT (h.queued_at = CAST(@after_queued_at AS TEXT) AND h.lease_id >= CAST(@after_lease AS TEXT))
   AND (CAST(@tier AS TEXT) = '' OR h.tier = CAST(@tier AS TEXT))
 ORDER BY h.queued_at DESC, h.lease_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: CountJobStates :many
-- How many of the newest @max_rows jobs billet was assigned in [@since, @until),
-- every repository's, there are by repository, tier, GitHub's result, and
-- whether a lease's end and a start are recorded: the columns a job's state is
-- worded from (internal/api's jobStateOf), counted here and worded there, so
-- there is one rule. The caller asks for one row past its bound, so the groups'
-- sum says whether the window held more.
--
-- BOUNDED BY ROWS, NEWEST FIRST, as ListJobFacts is: a 30-day window of a busy
-- deployment is read no further than the statistics read it, and what a bound
-- leaves out is the window's oldest jobs, whichever repository's they are.
--
-- WINDOWED ON queued_at, as ListJobSummaries is, and NOT BY WORKFLOW: a
-- workflow's ref carries its branch, and a window of pull requests would be a
-- group each.
--
-- THE REPOSITORY IS COMPARED IN GO, without case, by the caller that decides
-- who may see each group, as the list compares it.
SELECT w.repo, w.proved_repository_id, w.proved_owner_id, w.tier, w.result, w.concluded, w.started,
       CAST(COUNT(*) AS BIGINT) AS jobs
  FROM (SELECT COALESCE(h.repo, '') AS repo,
               CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
               CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id,
               h.tier, h.result,
               CAST(CASE WHEN COALESCE(h.conclusion, '') = '' THEN 0 ELSE 1 END AS BIGINT) AS concluded,
               CAST(CASE WHEN COALESCE(h.started_at, '') = '' THEN 0 ELSE 1 END AS BIGINT) AS started
          FROM job_history h
         WHERE h.queued_at >= CAST(@since AS TEXT)
           AND h.queued_at < CAST(@until AS TEXT)
         ORDER BY h.queued_at DESC, h.lease_id DESC
         LIMIT CAST(@max_rows AS BIGINT)) w
 GROUP BY w.repo, w.proved_repository_id, w.proved_owner_id, w.tier, w.result, w.concluded, w.started
 ORDER BY w.repo, w.proved_repository_id, w.proved_owner_id, w.tier, w.result, w.concluded, w.started;

-- name: ListCountedJobsOfOwner :many
-- The jobs CountJobStates counts, for one owner's every repository, each by what its state is
-- worded from, newest assignment first and bounded by the same rows: read when the shared count
-- of a window was cut, merged with the rest of a person's scope under one bound and grouped in
-- Go (#519), so a person's counts and whether they are partial are their own jobs'. The owner as
-- ListJobFactsOfOwner matches it.
SELECT h.lease_id, h.queued_at, COALESCE(h.repo, '') AS repo,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id, h.tier, h.result,
       CAST(CASE WHEN COALESCE(h.conclusion, '') = '' THEN 0 ELSE 1 END AS BIGINT) AS concluded,
       CAST(CASE WHEN COALESCE(h.started_at, '') = '' THEN 0 ELSE 1 END AS BIGINT) AS started
  FROM job_history h
 WHERE h.queued_at >= CAST(@since AS TEXT)
   AND h.queued_at < CAST(@until AS TEXT)
   AND LOWER(COALESCE(h.repo, '')) LIKE CAST(@owner_prefix AS TEXT)
   AND LOWER(COALESCE(h.repo, '')) NOT LIKE CAST(@nested AS TEXT)
   AND NOT (h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0)
 ORDER BY h.queued_at DESC, h.lease_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListCountedJobsOfRepository :many
-- ListCountedJobsOfOwner for one repository, compared without case.
SELECT h.lease_id, h.queued_at, COALESCE(h.repo, '') AS repo,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id, h.tier, h.result,
       CAST(CASE WHEN COALESCE(h.conclusion, '') = '' THEN 0 ELSE 1 END AS BIGINT) AS concluded,
       CAST(CASE WHEN COALESCE(h.started_at, '') = '' THEN 0 ELSE 1 END AS BIGINT) AS started
  FROM job_history h
 WHERE h.queued_at >= CAST(@since AS TEXT)
   AND h.queued_at < CAST(@until AS TEXT)
   AND LOWER(COALESCE(h.repo, '')) = CAST(@repo AS TEXT)
   AND NOT (h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0)
 ORDER BY h.queued_at DESC, h.lease_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListCountedJobsOfOwnerID :many
-- ListCountedJobsOfOwner for the owner GitHub knows by @owner_id (#519), whatever
-- name each job was recorded under, through job_history_owner_queued, whose
-- predicate owner_id > 0 the query states.
SELECT h.lease_id, h.queued_at, COALESCE(h.repo, '') AS repo,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id, h.tier, h.result,
       CAST(CASE WHEN COALESCE(h.conclusion, '') = '' THEN 0 ELSE 1 END AS BIGINT) AS concluded,
       CAST(CASE WHEN COALESCE(h.started_at, '') = '' THEN 0 ELSE 1 END AS BIGINT) AS started
  FROM job_history h
 WHERE h.owner_id = CAST(@owner_id AS BIGINT) AND h.owner_id > 0
   AND h.queued_at >= CAST(@since AS TEXT)
   AND h.queued_at < CAST(@until AS TEXT)
   AND h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0
 ORDER BY h.queued_at DESC, h.lease_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListCountedJobsOfRepositoryID :many
-- ListCountedJobsOfOwnerID for the repository GitHub knows by @repository_id,
-- through job_history_repository_queued.
SELECT h.lease_id, h.queued_at, COALESCE(h.repo, '') AS repo,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id, h.tier, h.result,
       CAST(CASE WHEN COALESCE(h.conclusion, '') = '' THEN 0 ELSE 1 END AS BIGINT) AS concluded,
       CAST(CASE WHEN COALESCE(h.started_at, '') = '' THEN 0 ELSE 1 END AS BIGINT) AS started
  FROM job_history h
 WHERE h.repository_id = CAST(@repository_id AS BIGINT) AND h.repository_id > 0
   AND h.queued_at >= CAST(@since AS TEXT)
   AND h.queued_at < CAST(@until AS TEXT)
   AND h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0
 ORDER BY h.queued_at DESC, h.lease_id DESC
 LIMIT CAST(@max_rows AS BIGINT);


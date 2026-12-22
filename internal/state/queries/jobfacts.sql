-- What `billet jobs stats` and `billet jobs rightsize` read back: every job that
-- started in a window, with what the host measured it do.

-- name: ListJobFacts :many
-- The jobs that started in [@since, @until), newest start first, bounded: a
-- window past the bound loses its oldest jobs, and the caller says it did.
--
-- WINDOWED ON started_at, the moment GitHub gave the job to a runner, which every
-- job in a report therefore has: a job GitHub never started has no duration, no
-- usage worth comparing and no result of its own to rate. Served by
-- job_history_started_idx, with the usage row found by its primary key.
--
-- THE RUN IS THE ONE THAT STARTED, as ListJobsOfRun reads it: a pooled runner
-- launched for one run's job may be given another run's.
--
-- has_usage SAYS WHETHER A REPORT EXISTS, because every usage column below is
-- zero both for a report that measured zero and for no report at all; a reader
-- that took the zeros would call an unmeasured job idle.
SELECT h.lease_id, h.tier, COALESCE(h.node, '') AS node, COALESCE(h.repo, '') AS repo,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id,
       h.workflow_ref, h.job_name,
       CAST(CASE WHEN h.github_run_id > 0 THEN h.github_run_id ELSE COALESCE(h.run_id, 0) END
            AS BIGINT) AS run_id,
       h.run_attempt, h.result, COALESCE(h.conclusion, '') AS conclusion, h.disruption,
       COALESCE(h.started_at, '') AS started_at, h.result_at, h.github_queued_at, h.github_started_at,
       h.vcpu, h.memory, h.price_micros_per_hour, h.instance_type,
       CAST(CASE WHEN u.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS has_usage,
       COALESCE(u.unmeasured, '') AS unmeasured,
       CAST(COALESCE(u.window_ms, 0) AS BIGINT) AS window_ms,
       CAST(COALESCE(u.cpu_user_us, 0) AS BIGINT) AS cpu_user_us,
       CAST(COALESCE(u.cpu_system_us, 0) AS BIGINT) AS cpu_system_us,
       CAST(COALESCE(u.guest_cpu_us, 0) AS BIGINT) AS guest_cpu_us,
       CAST(COALESCE(u.memory_peak_bytes, 0) AS BIGINT) AS memory_peak_bytes,
       CAST(COALESCE(u.oom_kills, 0) AS BIGINT) AS oom_kills,
       CAST(COALESCE(u.cpu_some_us, 0) AS BIGINT) AS cpu_some_us,
       CAST(COALESCE(u.energy_active_uj, 0) AS BIGINT) AS energy_active_uj,
       CAST(COALESCE(u.energy_idle_uj, 0) AS BIGINT) AS energy_idle_uj,
       COALESCE(u.energy_source, '') AS energy_source,
       h.image_cache, h.actions_cache, h.sticky_cache, h.git_cache, h.bazel_cache, h.go_cache,
       h.npm_cache
  FROM job_history h
  LEFT JOIN job_usage u ON u.lease_id = h.lease_id
 WHERE h.started_at IS NOT NULL
   AND h.started_at >= CAST(@since AS TEXT)
   AND h.started_at < CAST(@until AS TEXT)
 ORDER BY h.started_at DESC, h.lease_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListJobFactsOfOwner :many
-- ListJobFacts for one owner's every repository, bounded by the same rows: what a person's
-- statistics are read again from, owner by owner and repository by repository, when the shared
-- read of a window was cut (#519), so neither their figures nor whether they are partial say
-- anything of another's jobs: another's job is a job that does not exist (ADR-035).
--
-- THE NAME AS A GRANT READS IT (webauth.Scope.Sees): @owner_prefix is 'owner/_%' and @nested
-- 'owner/%/%', the owner a GitHub login checked in Go to hold no pattern character, so a name
-- with nothing after its owner, or with a path past its repository, is never counted in it.
SELECT h.lease_id, h.tier, COALESCE(h.node, '') AS node, COALESCE(h.repo, '') AS repo,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id,
       h.workflow_ref, h.job_name,
       CAST(CASE WHEN h.github_run_id > 0 THEN h.github_run_id ELSE COALESCE(h.run_id, 0) END
            AS BIGINT) AS run_id,
       h.run_attempt, h.result, COALESCE(h.conclusion, '') AS conclusion, h.disruption,
       COALESCE(h.started_at, '') AS started_at, h.result_at, h.github_queued_at, h.github_started_at,
       h.vcpu, h.memory, h.price_micros_per_hour, h.instance_type,
       CAST(CASE WHEN u.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS has_usage,
       COALESCE(u.unmeasured, '') AS unmeasured,
       CAST(COALESCE(u.window_ms, 0) AS BIGINT) AS window_ms,
       CAST(COALESCE(u.cpu_user_us, 0) AS BIGINT) AS cpu_user_us,
       CAST(COALESCE(u.cpu_system_us, 0) AS BIGINT) AS cpu_system_us,
       CAST(COALESCE(u.guest_cpu_us, 0) AS BIGINT) AS guest_cpu_us,
       CAST(COALESCE(u.memory_peak_bytes, 0) AS BIGINT) AS memory_peak_bytes,
       CAST(COALESCE(u.oom_kills, 0) AS BIGINT) AS oom_kills,
       CAST(COALESCE(u.cpu_some_us, 0) AS BIGINT) AS cpu_some_us,
       CAST(COALESCE(u.energy_active_uj, 0) AS BIGINT) AS energy_active_uj,
       CAST(COALESCE(u.energy_idle_uj, 0) AS BIGINT) AS energy_idle_uj,
       COALESCE(u.energy_source, '') AS energy_source,
       h.image_cache, h.actions_cache, h.sticky_cache, h.git_cache, h.bazel_cache, h.go_cache,
       h.npm_cache
  FROM job_history h
  LEFT JOIN job_usage u ON u.lease_id = h.lease_id
 WHERE h.started_at IS NOT NULL
   AND h.started_at >= CAST(@since AS TEXT)
   AND h.started_at < CAST(@until AS TEXT)
   AND LOWER(COALESCE(h.repo, '')) LIKE CAST(@owner_prefix AS TEXT)
   AND LOWER(COALESCE(h.repo, '')) NOT LIKE CAST(@nested AS TEXT)
   AND NOT (h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0)
 ORDER BY h.started_at DESC, h.lease_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListJobFactsOfRepository :many
-- ListJobFacts for one repository, compared without case, bounded by the same rows, for the
-- same reason as ListJobFactsOfOwner.
SELECT h.lease_id, h.tier, COALESCE(h.node, '') AS node, COALESCE(h.repo, '') AS repo,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id,
       h.workflow_ref, h.job_name,
       CAST(CASE WHEN h.github_run_id > 0 THEN h.github_run_id ELSE COALESCE(h.run_id, 0) END
            AS BIGINT) AS run_id,
       h.run_attempt, h.result, COALESCE(h.conclusion, '') AS conclusion, h.disruption,
       COALESCE(h.started_at, '') AS started_at, h.result_at, h.github_queued_at, h.github_started_at,
       h.vcpu, h.memory, h.price_micros_per_hour, h.instance_type,
       CAST(CASE WHEN u.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS has_usage,
       COALESCE(u.unmeasured, '') AS unmeasured,
       CAST(COALESCE(u.window_ms, 0) AS BIGINT) AS window_ms,
       CAST(COALESCE(u.cpu_user_us, 0) AS BIGINT) AS cpu_user_us,
       CAST(COALESCE(u.cpu_system_us, 0) AS BIGINT) AS cpu_system_us,
       CAST(COALESCE(u.guest_cpu_us, 0) AS BIGINT) AS guest_cpu_us,
       CAST(COALESCE(u.memory_peak_bytes, 0) AS BIGINT) AS memory_peak_bytes,
       CAST(COALESCE(u.oom_kills, 0) AS BIGINT) AS oom_kills,
       CAST(COALESCE(u.cpu_some_us, 0) AS BIGINT) AS cpu_some_us,
       CAST(COALESCE(u.energy_active_uj, 0) AS BIGINT) AS energy_active_uj,
       CAST(COALESCE(u.energy_idle_uj, 0) AS BIGINT) AS energy_idle_uj,
       COALESCE(u.energy_source, '') AS energy_source,
       h.image_cache, h.actions_cache, h.sticky_cache, h.git_cache, h.bazel_cache, h.go_cache,
       h.npm_cache
  FROM job_history h
  LEFT JOIN job_usage u ON u.lease_id = h.lease_id
 WHERE h.started_at IS NOT NULL
   AND h.started_at >= CAST(@since AS TEXT)
   AND h.started_at < CAST(@until AS TEXT)
   AND LOWER(COALESCE(h.repo, '')) = CAST(@repo AS TEXT)
   AND NOT (h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0)
 ORDER BY h.started_at DESC, h.lease_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListJobFactsOfOwnerID :many
-- ListJobFactsOfOwner for the owner GitHub knows by @owner_id (#519): the jobs whose
-- recorded owner id it is, whatever name each was recorded under, so a repository
-- renamed since its jobs ran is read whole. Each row's proved ids decide who is
-- shown it; a row whose ids are not proved for its run is read and admitted to
-- nobody by them. THE TERM owner_id > 0 IS job_history_owner_started's predicate,
-- which SQLite takes the partial index for only where the query carries it.
SELECT h.lease_id, h.tier, COALESCE(h.node, '') AS node, COALESCE(h.repo, '') AS repo,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id,
       h.workflow_ref, h.job_name,
       CAST(CASE WHEN h.github_run_id > 0 THEN h.github_run_id ELSE COALESCE(h.run_id, 0) END
            AS BIGINT) AS run_id,
       h.run_attempt, h.result, COALESCE(h.conclusion, '') AS conclusion, h.disruption,
       COALESCE(h.started_at, '') AS started_at, h.result_at, h.github_queued_at, h.github_started_at,
       h.vcpu, h.memory, h.price_micros_per_hour, h.instance_type,
       CAST(CASE WHEN u.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS has_usage,
       COALESCE(u.unmeasured, '') AS unmeasured,
       CAST(COALESCE(u.window_ms, 0) AS BIGINT) AS window_ms,
       CAST(COALESCE(u.cpu_user_us, 0) AS BIGINT) AS cpu_user_us,
       CAST(COALESCE(u.cpu_system_us, 0) AS BIGINT) AS cpu_system_us,
       CAST(COALESCE(u.guest_cpu_us, 0) AS BIGINT) AS guest_cpu_us,
       CAST(COALESCE(u.memory_peak_bytes, 0) AS BIGINT) AS memory_peak_bytes,
       CAST(COALESCE(u.oom_kills, 0) AS BIGINT) AS oom_kills,
       CAST(COALESCE(u.cpu_some_us, 0) AS BIGINT) AS cpu_some_us,
       CAST(COALESCE(u.energy_active_uj, 0) AS BIGINT) AS energy_active_uj,
       CAST(COALESCE(u.energy_idle_uj, 0) AS BIGINT) AS energy_idle_uj,
       COALESCE(u.energy_source, '') AS energy_source,
       h.image_cache, h.actions_cache, h.sticky_cache, h.git_cache, h.bazel_cache, h.go_cache,
       h.npm_cache
  FROM job_history h
  LEFT JOIN job_usage u ON u.lease_id = h.lease_id
 WHERE h.owner_id = CAST(@owner_id AS BIGINT) AND h.owner_id > 0
   AND h.started_at IS NOT NULL
   AND h.started_at >= CAST(@since AS TEXT)
   AND h.started_at < CAST(@until AS TEXT)
   AND h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0
 ORDER BY h.started_at DESC, h.lease_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListJobFactsOfRepositoryID :many
-- ListJobFactsOfOwnerID for the repository GitHub knows by @repository_id, through
-- job_history_repository_started.
SELECT h.lease_id, h.tier, COALESCE(h.node, '') AS node, COALESCE(h.repo, '') AS repo,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.repository_id ELSE 0 END AS BIGINT) AS proved_repository_id,
       CAST(CASE WHEN h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0 THEN h.owner_id ELSE 0 END AS BIGINT) AS proved_owner_id,
       h.workflow_ref, h.job_name,
       CAST(CASE WHEN h.github_run_id > 0 THEN h.github_run_id ELSE COALESCE(h.run_id, 0) END
            AS BIGINT) AS run_id,
       h.run_attempt, h.result, COALESCE(h.conclusion, '') AS conclusion, h.disruption,
       COALESCE(h.started_at, '') AS started_at, h.result_at, h.github_queued_at, h.github_started_at,
       h.vcpu, h.memory, h.price_micros_per_hour, h.instance_type,
       CAST(CASE WHEN u.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS has_usage,
       COALESCE(u.unmeasured, '') AS unmeasured,
       CAST(COALESCE(u.window_ms, 0) AS BIGINT) AS window_ms,
       CAST(COALESCE(u.cpu_user_us, 0) AS BIGINT) AS cpu_user_us,
       CAST(COALESCE(u.cpu_system_us, 0) AS BIGINT) AS cpu_system_us,
       CAST(COALESCE(u.guest_cpu_us, 0) AS BIGINT) AS guest_cpu_us,
       CAST(COALESCE(u.memory_peak_bytes, 0) AS BIGINT) AS memory_peak_bytes,
       CAST(COALESCE(u.oom_kills, 0) AS BIGINT) AS oom_kills,
       CAST(COALESCE(u.cpu_some_us, 0) AS BIGINT) AS cpu_some_us,
       CAST(COALESCE(u.energy_active_uj, 0) AS BIGINT) AS energy_active_uj,
       CAST(COALESCE(u.energy_idle_uj, 0) AS BIGINT) AS energy_idle_uj,
       COALESCE(u.energy_source, '') AS energy_source,
       h.image_cache, h.actions_cache, h.sticky_cache, h.git_cache, h.bazel_cache, h.go_cache,
       h.npm_cache
  FROM job_history h
  LEFT JOIN job_usage u ON u.lease_id = h.lease_id
 WHERE h.repository_id = CAST(@repository_id AS BIGINT) AND h.repository_id > 0
   AND h.started_at IS NOT NULL
   AND h.started_at >= CAST(@since AS TEXT)
   AND h.started_at < CAST(@until AS TEXT)
   AND h.github_run_id > 0 AND h.repository_run_id = h.github_run_id AND h.repository_id > 0 AND h.owner_id > 0
 ORDER BY h.started_at DESC, h.lease_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListJobDetailPage :many
-- One page of the per-sample detail still kept for the jobs that started in
-- [@since, @before_at), newest start first: each job's series and its guest
-- report, a flag saying which of the two exists, and nothing for a job with
-- neither. What `billet jobs rightsize` reads in place of one transaction a run
-- for each (#1016).
--
-- PAGED ON A KEYSET, (started_at, lease_id) DESC. The first page passes the
-- window's end as @before_at and an empty @before_lease; each next one passes
-- the last row's started_at and lease_id. @before_at IS THE RANGE'S ONLY UPPER
-- BOUND, so job_history_started_idx starts every page at its cursor. With the
-- window's end as a second bound beside it, a page could start its range there
-- and test the rows of every page before it again, reading each one's lease_id
-- from its row.
--
-- has_series and has_guest SAY WHETHER A ROW EXISTS, because every column below
-- them is empty both for a row that holds nothing and for no row at all.
--
-- A SERIES WHOSE RUN WINDOW IS KEPT FOR THE JOB'S OWN WINDOW (#2104) IS NOT JOINED
-- AT ALL, as a guest report whose peak is kept is not: has_window says the small
-- row is there, has_series is then 0, and the reader takes the run's figures from
-- the row. A row derived over a window the job's history no longer holds, or by
-- a derivation other than @window_revision, is not joined, and the series is read
-- as it was before any row.
--
-- A GUEST REPORT WHOSE MEMORY PEAK IS KEPT (#1043) IS NOT JOINED AT ALL: has_memory
-- says the small row is there, and has_guest is then 0, so a cold ledger reads no
-- page of the report. Its row is not merely left unselected: data comes before
-- every other column of job_guest_reports but its key, node, times, version,
-- schema and codec, so reading its counts and flags walks the blob's overflow
-- pages. The reader takes the peak from the small row.
SELECT h.lease_id, COALESCE(h.started_at, '') AS started_at,
       CAST(CASE WHEN s.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS has_series,
       CAST(COALESCE(s.codec, 0) AS BIGINT) AS series_codec,
       COALESCE(s.series, '') AS series,
       CAST(CASE WHEN g.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS has_guest,
       COALESCE(g.node, '') AS guest_node, COALESCE(g.recorded_at, '') AS guest_recorded_at,
       COALESCE(g.agent_version, '') AS guest_agent_version,
       CAST(COALESCE(g.agent_schema, 0) AS BIGINT) AS guest_agent_schema,
       CAST(COALESCE(g.codec, 0) AS BIGINT) AS guest_codec,
       COALESCE(g.data, '') AS guest_data,
       CAST(COALESCE(g.accepted, 0) AS BIGINT) AS guest_accepted,
       CAST(COALESCE(g.refused, 0) AS BIGINT) AS guest_refused,
       CAST(COALESCE(g.dropped_bytes, 0) AS BIGINT) AS guest_dropped_bytes,
       CAST(COALESCE(g.hello, 0) AS BIGINT) AS guest_hello,
       CAST(COALESCE(g.final_seen, 0) AS BIGINT) AS guest_final_seen,
       CAST(COALESCE(g.node_restarted, 0) AS BIGINT) AS guest_node_restarted,
       g.first_received_at AS guest_first_received_at, g.last_received_at AS guest_last_received_at,
       CAST(CASE WHEN m.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS has_memory,
       CAST(COALESCE(m.kept_whole, 0) AS BIGINT) AS memory_kept_whole,
       CAST(COALESCE(m.samples, 0) AS BIGINT) AS memory_samples,
       m.peak_used_bytes AS memory_peak_used_bytes, m.peak_total_bytes AS memory_peak_total_bytes,
       CAST(CASE WHEN w.lease_id IS NULL THEN 0 ELSE 1 END AS BIGINT) AS has_window,
       CAST(COALESCE(w.readable, 0) AS BIGINT) AS window_readable,
       w.span_ns AS window_span_ns, w.covered_ns AS window_covered_ns,
       w.inner_span_ns AS window_inner_span_ns, w.inner_covered_ns AS window_inner_covered_ns,
       w.inner_cpu_us AS window_inner_cpu_us
  FROM job_history h
  LEFT JOIN job_run_windows w ON w.lease_id = h.lease_id AND w.started_at = h.started_at
        AND w.result_at = h.result_at AND w.revision = CAST(@window_revision AS BIGINT)
  LEFT JOIN job_series s ON s.lease_id = h.lease_id AND w.lease_id IS NULL
  LEFT JOIN job_guest_memory m ON m.lease_id = h.lease_id
  LEFT JOIN job_guest_reports g ON g.lease_id = h.lease_id AND m.lease_id IS NULL
 WHERE h.started_at IS NOT NULL
   AND h.started_at >= CAST(@since AS TEXT)
   AND h.started_at <= CAST(@before_at AS TEXT)
   AND (h.started_at < CAST(@before_at AS TEXT) OR h.lease_id < CAST(@before_lease AS TEXT))
   AND (s.lease_id IS NOT NULL OR g.lease_id IS NOT NULL OR m.lease_id IS NOT NULL
        OR w.lease_id IS NOT NULL)
 ORDER BY h.started_at DESC, h.lease_id DESC
 LIMIT CAST(@max_rows AS BIGINT);

-- name: EarliestJobStart :one
-- The earliest start any job's history records, '' when it records none: the
-- statistics compare a window with the one before it only where the ledger was
-- recording then, since a deployment younger than that window saw none of its
-- jobs. Served by job_history_started_idx.
SELECT CAST(COALESCE(MIN(started_at), '') AS TEXT) AS started_at
  FROM job_history
 WHERE started_at IS NOT NULL AND started_at <> '';

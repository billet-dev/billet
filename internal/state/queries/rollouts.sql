-- Rollout queries: one durable fleet decision, and where every component of it
-- has got to.
--
-- THE STATEMENTS HERE ARE internal/rollout's, NOT internal/state's, and that is
-- deliberate: the ledger's SQL lives in one directory so the guards that police
-- it -- the prepare-against-the-migrated-schema check, the read/write
-- classification, the ASCII rule and the wildcard ban -- cover every domain
-- rather than only the ones that happened to be converted first.
-- internal/rollout binds them through state.ReadQueries / state.WriteQueries.

-- name: HighestRolloutGeneration :one
-- The highest generation any rollout has ever carried.
--
-- CAST(COALESCE(...)) because sqlc types a bare MAX() -- and a bare
-- COALESCE(MAX(), 0) -- as interface{}. Zero on an empty table, so the caller's
-- +1 makes the first rollout generation 1, which the table's CHECK requires.
SELECT CAST(COALESCE(MAX(generation), 0) AS BIGINT) FROM rollouts;

-- name: InsertRollout :exec
-- Record one fleet decision.
--
-- finished_at and terminal_reason are written empty rather than parameterised:
-- a rollout being inserted has not finished, and there is no value a caller
-- could legitimately pass.
INSERT INTO rollouts
     (id, generation, channel, target_version, target_digest, policy,
      controller_phase, prior_version, state, created_by, created_at,
      finished_at, terminal_reason)
VALUES (@id, @generation, @channel, @target_version, @target_digest, @policy,
        @controller_phase, @prior_version, @state, @created_by, @created_at,
        '', '');

-- name: InsertRolloutNode :exec
-- Enrol one host in a rollout, at the phase every host starts in.
--
-- The set of hosts is a SNAPSHOT taken when the rollout starts, so this is only
-- ever called from Start: a host that registers later is running whatever it was
-- installed with and is not part of a decision taken before it existed.
INSERT INTO rollout_nodes
     (rollout_id, node, phase, attempts, next_attempt_at, blocker,
      prior_release, rollback_result, exempt_reason, updated_at,
      dispatch_epoch, converged_digest, last_refusal)
VALUES (@rollout_id, @node, @phase, 0, '', '', '', '', '', @updated_at, 0, '', '');

-- name: ReadRolloutInState :one
-- The rollout in one state.
--
-- A :one AND ONLY SAFE FOR 'open', which is the single state carrying a partial
-- unique index (rollouts_open). Its one caller passes StateOpen; a caller that
-- passed 'completed' would get an arbitrary one of many rows, which is why the
-- state stays a parameter naming the Go constant rather than a literal here that
-- would read as a guarantee this statement cannot make.
SELECT id, generation, channel, target_version, target_digest, policy,
       controller_phase, prior_version, state, created_by, created_at,
       finished_at, terminal_reason
  FROM rollouts WHERE state = @state;

-- name: ListRolloutHistory :many
-- Rollouts newest first, for the operator's report.
SELECT id, generation, channel, target_version, target_digest, policy,
       controller_phase, prior_version, state, created_by, created_at,
       finished_at, terminal_reason
  FROM rollouts ORDER BY generation DESC LIMIT CAST(@max_rows AS BIGINT);

-- name: ReadNewestRolloutForTarget :one
-- The newest rollout, in any state, to one manifest digest: what an automatic
-- start consults before it would restart bytes an operator abandoned.
SELECT id, generation, channel, target_version, target_digest, policy,
       controller_phase, prior_version, state, created_by, created_at,
       finished_at, terminal_reason
  FROM rollouts WHERE target_digest = @target_digest ORDER BY generation DESC LIMIT 1;

-- name: ReadRolloutControllerPhase :one
-- Where the control plane itself has got to in one rollout.
SELECT controller_phase FROM rollouts WHERE id = @id;

-- name: AdvanceRolloutController :exec
-- Move the control plane's own phase, refusing if it moved underneath us.
--
-- THE PHASE IS IN THE WHERE as well as the SET. The caller read it inside this
-- transaction and validated the transition; repeating it here means the write
-- can never land on a row it did not read.
UPDATE rollouts SET controller_phase = @controller_phase
 WHERE id = @id AND controller_phase = @expect_phase;

-- name: FinishRollout :exec
-- Close a rollout, refusing one that is no longer open.
UPDATE rollouts
   SET state = @state, finished_at = @finished_at, terminal_reason = @terminal_reason
 WHERE id = @id AND state = @expect_state;

-- name: ReadRolloutNodeProgress :one
-- One host's phase and attempt count, read against the row a write will act on.
SELECT phase, attempts FROM rollout_nodes
 WHERE rollout_id = @rollout_id AND node = @node;

-- name: AdvanceRolloutNode :exec
-- Move one host through the rollout state machine.
--
-- THE THREE CASE COLUMNS ARE WRITE-ONCE-OR-KEEP, not optional parameters: a
-- prior release, a dispatch epoch and a converged digest are each recorded by
-- whichever pass first learns them, and every later pass passes nothing and must
-- not erase what is there. Expressed in SQL rather than by building the
-- statement two ways, because a branch applied in one path and forgotten in
-- another is how a rollback loses the release it was meant to return to.
--
-- last_refusal IS WRITTEN ONLY WHEN THE CALLER SAYS SO (set_last_refusal = 1):
-- the failed-dispatch path writes the reason, the successful dispatch writes an
-- empty one, and every other transition passes 0 and keeps what is there. An
-- empty parameter cannot stand for "keep it", because clearing is a write of
-- exactly that empty value.
UPDATE rollout_nodes
   SET phase = @phase, attempts = @attempts, next_attempt_at = @next_attempt_at,
       blocker = @blocker, rollback_result = @rollback_result,
       exempt_reason = @exempt_reason,
       prior_release = CASE WHEN CAST(@prior_release AS TEXT) = ''
                            THEN prior_release ELSE CAST(@prior_release AS TEXT) END,
       dispatch_epoch = CASE WHEN CAST(@dispatch_epoch AS BIGINT) = 0
                            THEN dispatch_epoch ELSE CAST(@dispatch_epoch AS BIGINT) END,
       converged_digest = CASE WHEN CAST(@converged_digest AS TEXT) = ''
                              THEN converged_digest ELSE CAST(@converged_digest AS TEXT) END,
       last_refusal = CASE WHEN CAST(@set_last_refusal AS BIGINT) = 1
                           THEN CAST(@last_refusal AS TEXT) ELSE last_refusal END,
       updated_at = @updated_at
 WHERE rollout_id = @rollout_id AND node = @node AND phase = @expect_phase;

-- name: ListRolloutNodes :many
-- Where every host in one rollout has got to, in a stable order.
SELECT node, phase, attempts, next_attempt_at, blocker, prior_release,
       rollback_result, exempt_reason, updated_at, dispatch_epoch,
       converged_digest, last_refusal
  FROM rollout_nodes WHERE rollout_id = @rollout_id ORDER BY node;

-- name: ListRolloutNodeSteps :many
-- Where every host in one rollout has got to and since when, and the backend each last
-- registered, empty for one whose registration is gone. ONE READ for the report, which has
-- a second for it whatever the size of the fleet.
SELECT r.node, r.phase, r.updated_at, COALESCE(n.provider, '') AS provider
  FROM rollout_nodes r LEFT JOIN nodes n ON n.name = r.node
 WHERE r.rollout_id = @rollout_id ORDER BY r.node;

-- name: ListRolloutNodePhases :many
-- Just the phase of every host in one rollout, for the completion check.
--
-- SEPARATE FROM ListRolloutNodes because the completion check reads every host
-- on every pass and needs two columns of the eleven; the projection is the
-- difference between a cheap question and the whole table.
SELECT node, phase FROM rollout_nodes
 WHERE rollout_id = @rollout_id ORDER BY node;

-- name: ListJobOutcomesByMinute :many
-- What became of the jobs queued in a window, by the minute it was queued in, the minute
-- it became known, the host and the provider: started, failed to launch before a job
-- started, or lost by billet after one did. A job still waiting, and one GitHub took back
-- before it started, is in none. The words are alloc.LaunchFailedReason and lease's
-- disruptions; one an outside party or an operator's own limit caused is not billet's
-- failure and is not here. A host billet stopped hearing from may be running its job still,
-- so that one is lost only once GitHub says it failed, and from then.
--
-- AN OPEN LEASE ANSWERS FOR A FAILURE THE HISTORY DOES NOT HOLD YET: a job's row is given
-- its failure only when its lease closes, and a launch that failed keeps its lease until
-- its compute is proved gone, which may be never. It is dated by when its host gave up on
-- it, before and after the lease closes alike. THE PROVIDER IS THE LEASE'S UNTIL THEN, as
-- binding wrote it, or a host's own failures would be missing from what is usual of its kind.
--
-- A LOSS IS KNOWN ONCE ALL THAT MAKES IT ONE IS: GitHub's word that the job started can
-- reach the ledger after the host's that it was lost, and dated by the host's alone it
-- would change a minute already judged.
--
-- A JOB GITHUB SAYS SUCCEEDED was lost by nobody, whatever was found of its guest meanwhile.
--
-- A FAILED LAUNCH IS ONE ITS HOST BEGAN (launched_at). A launch GitHub cancelled before
-- any host took it, and one a draining host refused, end with the same reason, which
-- jobstranded.sql needs, and are no failure of billet's: a rollout drains every host. A
-- host that refuses before it begins is the other signal's, as one that starts nothing.
-- One whose runner GitHub never registered is counted, and counted apart too: a release
-- that broke registering looks the same here as GitHub not answering.
--
-- ONE WHOSE RUNNER GITHUB HAD REGISTERED may close as failed with no reason, and that is
-- its word for it: the listener gives none, since a reason is what other passes act on.
-- WHATEVER ELSE A ROW SAYS, a job GitHub gave a start or a result is no failed launch.
SELECT node, provider, CAST(queued_minute AS TEXT) AS queued_minute,
       CAST(at_minute AS TEXT) AS at_minute, CAST(SUM(started) AS BIGINT) AS started,
       CAST(SUM(launch_failed) AS BIGINT) AS launch_failed,
       CAST(SUM(unregistered) AS BIGINT) AS unregistered, CAST(SUM(lost) AS BIGINT) AS lost
  FROM (
    SELECT COALESCE(s.node, '') AS node,
           COALESCE(NULLIF(s.chosen_provider, ''), o.chosen_provider, '') AS provider,
           CAST(substr(s.queued_at, 1, 16) AS TEXT) AS queued_minute,
           CAST(substr(s.started_at, 1, 16) AS TEXT) AS at_minute, 1 AS started, 0 AS launch_failed, 0 AS unregistered, 0 AS lost
      FROM job_history s
      LEFT JOIN leases o ON o.id = s.lease_id
     WHERE s.queued_at >= @since AND s.queued_at < @until AND COALESCE(s.started_at, '') <> ''
    UNION ALL
    SELECT COALESCE(f.node, '') AS node,
           COALESCE(NULLIF(f.chosen_provider, ''), l.chosen_provider, '') AS provider,
           CAST(substr(f.queued_at, 1, 16) AS TEXT) AS queued_minute,
           CAST(substr(CASE WHEN 'billet:launch-failed' IN (f.failure_reason, COALESCE(l.failure_reason, ''))
                            THEN COALESCE(NULLIF(f.custody_at, ''), NULLIF(f.teardown_at, ''), f.finished_at)
                            ELSE f.finished_at END, 1, 16) AS TEXT) AS at_minute,
           0 AS started, 1 AS launch_failed,
           CASE WHEN f.registered_at = '' THEN 1 ELSE 0 END AS unregistered, 0 AS lost
      FROM job_history f
      LEFT JOIN leases l ON l.id = f.lease_id
     WHERE f.queued_at >= @since AND f.queued_at < @until AND COALESCE(f.started_at, '') = ''
       AND f.launched_at <> '' AND f.result = ''
       AND (('billet:launch-failed' IN (f.failure_reason, COALESCE(l.failure_reason, ''))
             AND COALESCE(NULLIF(f.custody_at, ''), NULLIF(f.teardown_at, ''), f.finished_at, '') <> '')
            OR (COALESCE(f.conclusion, '') = 'failed' AND f.failure_reason = '' AND f.registered_at <> ''
                AND COALESCE(f.finished_at, '') <> ''))
    UNION ALL
    SELECT COALESCE(d.node, '') AS node,
           COALESCE(NULLIF(d.chosen_provider, ''), o.chosen_provider, '') AS provider,
           CAST(substr(d.queued_at, 1, 16) AS TEXT) AS queued_minute,
           CAST(substr(CASE WHEN d.disruption = 'node-forgotten' AND d.result_at > d.disrupted_at
                                 AND d.result_at > d.started_at THEN d.result_at
                            WHEN d.started_at > d.disrupted_at THEN d.started_at
                            ELSE d.disrupted_at END, 1, 16) AS TEXT) AS at_minute,
           0 AS started, 0 AS launch_failed, 0 AS unregistered, 1 AS lost
      FROM job_history d
      LEFT JOIN leases o ON o.id = d.lease_id
     WHERE d.queued_at >= @since AND d.queued_at < @until AND COALESCE(d.started_at, '') <> ''
       AND d.disrupted_at <> '' AND LOWER(d.result) <> 'succeeded'
       AND (d.disruption IN ('guest-absent', 'root-pool-full', 'egress-unrestored')
            OR (d.disruption = 'node-forgotten' AND LOWER(d.result) = 'failed'))
  ) AS outcomes
 GROUP BY node, provider, queued_minute, at_minute
 ORDER BY at_minute, queued_minute, node, provider;

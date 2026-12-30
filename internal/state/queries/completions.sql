-- name: PendingCompletionOfLease :one
-- What is on file of one lease's completion.
--
-- Read INSIDE the same transaction as the write it decides, because the disposition (retired,
-- or actionable) and what a completion told again keeps both describe the row it replaces.
SELECT tier, request_id, lease_id, run_id, result, lease_epoch, lease_node, outcome,
       release_only, message_id, retired, acknowledged, job_id, job_owner,
       job_repository, job_workflow_ref, job_event, job_runner_assigned_at, job_finished_at
  FROM pending_completions
 WHERE tier = @tier AND request_id = @request_id AND lease_id = @lease_id;

-- name: UpsertPendingCompletion :exec
-- Durably record a result-delivery obligation, as PutPendingCompletion merged it with the row.
INSERT INTO pending_completions
	(tier, request_id, lease_id, run_id, result, lease_epoch, lease_node, outcome,
	 release_only, message_id, retired, acknowledged, job_id, job_owner,
	 job_repository, job_workflow_ref, job_event, job_runner_assigned_at, job_finished_at)
	VALUES (@tier, @request_id, @lease_id, @run_id, @result, @lease_epoch, @lease_node,
	        @outcome, @release_only, @message_id, @retired, @acknowledged, @job_id,
	        @job_owner, @job_repository, @job_workflow_ref, @job_event,
	        @job_runner_assigned_at, @job_finished_at)
	ON CONFLICT(tier, request_id, lease_id) DO UPDATE SET
		run_id=excluded.run_id,
		result=excluded.result,
		lease_epoch=excluded.lease_epoch,
		lease_node=excluded.lease_node,
		outcome=excluded.outcome,
		release_only=excluded.release_only,
		message_id=excluded.message_id,
		retired=excluded.retired,
		acknowledged=excluded.acknowledged,
		job_id=excluded.job_id,
		job_owner=excluded.job_owner,
		job_repository=excluded.job_repository,
		job_workflow_ref=excluded.job_workflow_ref,
		job_event=excluded.job_event,
		job_runner_assigned_at=excluded.job_runner_assigned_at,
		job_finished_at=excluded.job_finished_at;

-- name: RetirePendingCompletion :exec
-- Make replay a no-op BEFORE deletion is attempted.
UPDATE pending_completions SET retired = 1
 WHERE tier = @tier AND request_id = @request_id AND lease_id = @lease_id;

-- name: AcknowledgePendingCompletion :exec
-- Record that GitHub will not redeliver this completion.
UPDATE pending_completions SET acknowledged = 1
 WHERE tier = @tier AND request_id = @request_id AND lease_id = @lease_id;

-- name: DeleteSettledCompletion :exec
-- Remove what is both retired and acknowledged.
--
-- Paired with each of the two above in one transaction: a row may only go once
-- GitHub will not redeliver it AND settlement is durable, and whichever of the
-- two happens second is what removes it.
DELETE FROM pending_completions
 WHERE tier = @tier AND request_id = @request_id AND lease_id = @lease_id
   AND retired = 1 AND acknowledged = 1;

-- name: ListPendingCompletions :many
-- One tier's outstanding obligations.
SELECT tier, request_id, lease_id, run_id, result, lease_epoch, lease_node, outcome,
       release_only, message_id, retired, acknowledged, job_id, job_owner,
       job_repository, job_workflow_ref, job_event, job_runner_assigned_at, job_finished_at
  FROM pending_completions WHERE tier = @tier ORDER BY request_id, lease_id;

-- name: ListOwedCompletions :many
-- Every tier's completions not settled yet, for the start that names those no configured tier serves.
SELECT tier, request_id, lease_id, run_id, result, lease_epoch, lease_node, outcome,
       release_only, message_id, retired, acknowledged, job_id, job_owner,
       job_repository, job_workflow_ref, job_event, job_runner_assigned_at, job_finished_at
  FROM pending_completions WHERE retired = 0 ORDER BY tier, request_id, lease_id;

-- name: CountPendingCompletions :one
-- Every completion on record. Read on both sides of migration 191, so it names no column.
SELECT COUNT(*) FROM pending_completions;

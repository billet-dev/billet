-- Workspace schedules, their runs, and the task a create asks its workspace's agent to do
-- (migration 118, #1321), and which grant made and last changed each schedule (migration 136,
-- #1656). Every time is alloc's fixed-width UTC timestamp, so text order
-- is time order.

-- name: InsertWorkspaceSchedule :exec
INSERT INTO workspace_schedules
   (id, owner, organisation, owner_id, organisation_id, repository, repository_id, name, ref,
    golden_id, prompt, agent, permission_mode, time_limit_s, end_policy, keep_hours,
    rule_interval, rule_unit, rule_days, rule_position, rule_kind, rule_at, anchor, timezone,
    next_slot, paused_at, deleted_at, created_by, created_at, updated_at, epoch, made_by_client,
    made_own_hand, changed_by_client, changed_own_hand, made_by_credential, changed_by_credential,
    max_suspended)
VALUES (@id, @owner, @organisation, @owner_id, @organisation_id, @repository, @repository_id,
        @name, @ref, @golden_id, @prompt, @agent, @permission_mode, @time_limit_s, @end_policy,
        @keep_hours, @rule_interval, @rule_unit, @rule_days, @rule_position, @rule_kind, @rule_at,
        @anchor, @timezone, @next_slot, @paused_at, '', @created_by, @created_at, @created_at, 0,
        @made_by_client, @made_own_hand, @made_by_client, @made_own_hand, @made_by_credential,
        @made_by_credential, @max_suspended);

-- name: ReadWorkspaceSchedule :one
SELECT id, owner, organisation, owner_id, organisation_id, repository, repository_id, name, ref,
       golden_id, prompt, agent, permission_mode, time_limit_s, end_policy, keep_hours,
       rule_interval, rule_unit, rule_days, rule_position, rule_kind, rule_at, anchor, timezone,
       next_slot, paused_at, deleted_at, created_by, created_at, updated_at, epoch,
       made_by_client, made_own_hand, changed_by_client, changed_own_hand, made_by_credential,
       changed_by_credential, paused_by_revocation, paused_by_revocation_at, max_suspended
  FROM workspace_schedules WHERE id = @id;

-- name: ListWorkspaceSchedulesOfOwner :many
-- One owner's schedules by name, deleted ones only when asked for.
SELECT id, owner, organisation, owner_id, organisation_id, repository, repository_id, name, ref,
       golden_id, prompt, agent, permission_mode, time_limit_s, end_policy, keep_hours,
       rule_interval, rule_unit, rule_days, rule_position, rule_kind, rule_at, anchor, timezone,
       next_slot, paused_at, deleted_at, created_by, created_at, updated_at, epoch,
       made_by_client, made_own_hand, changed_by_client, changed_own_hand, made_by_credential,
       changed_by_credential, paused_by_revocation, paused_by_revocation_at, max_suspended
  FROM workspace_schedules
 WHERE owner_id = @owner_id AND (CAST(@include_deleted AS BIGINT) = 1 OR deleted_at = '')
 ORDER BY name, created_at
 LIMIT CAST(@max_rows AS BIGINT);

-- name: CountWorkspaceSchedulesOfOwner :one
-- The schedules an owner keeps, which their quota counts: a deleted one is not kept.
SELECT CAST(COUNT(*) AS BIGINT) FROM workspace_schedules
 WHERE owner_id = @owner_id AND deleted_at = '';

-- name: ListDueWorkspaceSchedules :many
-- Every schedule whose next slot has come, earliest first, past the cursor (@after_slot,
-- @after_id): what a pass fires, by its id and slot alone, so a row that no longer parses is
-- listed for its firing to pause rather than stopping the list, and a pass reads past a
-- schedule whose firing failed (#1424).
SELECT id, next_slot
  FROM workspace_schedules
 WHERE deleted_at = '' AND paused_at = '' AND next_slot <> '' AND next_slot <= @now
   AND (next_slot > @after_slot OR (next_slot = @after_slot AND id > @after_id))
 ORDER BY next_slot, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: PauseUnreadableWorkspaceSchedule :execrows
-- Pause a schedule whose row no longer parses, by its id alone, where it is not paused already
-- (#1424): its firing would fail every time, so it fires nothing more until its owner saves it.
UPDATE workspace_schedules
   SET paused_at = @paused_at, updated_at = @paused_at, epoch = epoch + 1
 WHERE id = @id AND paused_at = '' AND deleted_at = '';

-- name: SetWorkspaceSchedule :execrows
-- Write a schedule's mutable facts, fenced on its epoch: the grant that last changed it as the
-- writer read it, which only an edit's transaction moves (#1656).
UPDATE workspace_schedules
   SET ref = @ref, golden_id = @golden_id, prompt = @prompt, permission_mode = @permission_mode,
       time_limit_s = @time_limit_s, end_policy = @end_policy, keep_hours = @keep_hours,
       rule_interval = @rule_interval, rule_unit = @rule_unit, rule_days = @rule_days,
       rule_position = @rule_position, rule_kind = @rule_kind, rule_at = @rule_at,
       anchor = @anchor, timezone = @timezone, next_slot = @next_slot, paused_at = @paused_at,
       deleted_at = @deleted_at, updated_at = @updated_at, changed_by_client = @changed_by_client,
       changed_own_hand = @changed_own_hand, changed_by_credential = @changed_by_credential,
       paused_by_revocation = @paused_by_revocation, paused_by_revocation_at = @paused_by_revocation_at,
       max_suspended = @max_suspended, epoch = epoch + 1
 WHERE id = @id AND epoch = @epoch;

-- name: InsertWorkspaceScheduleRun :exec
INSERT INTO workspace_schedule_runs
   (id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
    time_limit_s, end_policy, keep_hours, start_by, ended_at, created_at)
VALUES (@id, @schedule_id, @owner_id, @slot, @manual, @admitted, @state, @outcome, @reason, 0,
        @time_limit_s, @end_policy, @keep_hours, @start_by, @ended_at, @created_at);

-- name: ReadWorkspaceScheduleRun :one
SELECT id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
       time_limit_s, end_policy, keep_hours, start_by, workspace_id, compute_id, workspace_name,
       renamed, conversation, launched_at, started_at, ended_at, agent_state, agent_event, agent_at, agent_seen_at,
       branch, branch_pushed, pr_number, pr_url, removal, remove_after, removal_detail, suspension,
       created_at, agent_restarts, agent_owner_starts, agent_owner_start_request, pr_by, publish, publish_detail,
       publish_since, start_commit
  FROM workspace_schedule_runs WHERE id = @id;

-- name: ListWorkspaceScheduleRuns :many
-- One schedule's runs, newest first.
SELECT id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
       time_limit_s, end_policy, keep_hours, start_by, workspace_id, compute_id, workspace_name,
       renamed, conversation, launched_at, started_at, ended_at, agent_state, agent_event, agent_at, agent_seen_at,
       branch, branch_pushed, pr_number, pr_url, removal, remove_after, removal_detail, suspension,
       created_at, agent_restarts, agent_owner_starts, agent_owner_start_request, pr_by, publish, publish_detail,
       publish_since, start_commit
  FROM workspace_schedule_runs
 WHERE schedule_id = @schedule_id
 ORDER BY created_at DESC, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListOpenWorkspaceScheduleRuns :many
-- Every run not yet ended, oldest first: what the controller carries one step.
SELECT id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
       time_limit_s, end_policy, keep_hours, start_by, workspace_id, compute_id, workspace_name,
       renamed, conversation, launched_at, started_at, ended_at, agent_state, agent_event, agent_at, agent_seen_at,
       branch, branch_pushed, pr_number, pr_url, removal, remove_after, removal_detail, suspension,
       created_at, agent_restarts, agent_owner_starts, agent_owner_start_request, pr_by, publish, publish_detail,
       publish_since, start_commit
  FROM workspace_schedule_runs
 WHERE state <> 'ended'
 ORDER BY created_at, id;

-- name: ListDueWorkspaceScheduleRemovals :many
-- Every ended run whose kept workspace's removal has come and is not yet asked.
SELECT id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
       time_limit_s, end_policy, keep_hours, start_by, workspace_id, compute_id, workspace_name,
       renamed, conversation, launched_at, started_at, ended_at, agent_state, agent_event, agent_at, agent_seen_at,
       branch, branch_pushed, pr_number, pr_url, removal, remove_after, removal_detail, suspension,
       created_at, agent_restarts, agent_owner_starts, agent_owner_start_request, pr_by, publish, publish_detail,
       publish_since, start_commit
  FROM workspace_schedule_runs
 WHERE remove_after <> '' AND remove_after <= @now AND removal = ''
 ORDER BY remove_after, id;

-- name: ListOpenWorkspaceScheduleSuspensions :many
-- Every ended run whose workspace's suspend is due or asked and not yet proved moot by the
-- workspace: a run billet ended before its agent finished, whose workspace stays.
SELECT id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
       time_limit_s, end_policy, keep_hours, start_by, workspace_id, compute_id, workspace_name,
       renamed, conversation, launched_at, started_at, ended_at, agent_state, agent_event, agent_at, agent_seen_at,
       branch, branch_pushed, pr_number, pr_url, removal, remove_after, removal_detail, suspension,
       created_at, agent_restarts, agent_owner_starts, agent_owner_start_request, pr_by, publish, publish_detail,
       publish_since, start_commit
  FROM workspace_schedule_runs
 WHERE suspension IN ('due', 'requested', 'refused')
 ORDER BY created_at, id;

-- name: ListAskedWorkspaceScheduleRemovals :many
-- Every run whose workspace's removal was asked and whose end is not yet known.
SELECT id, schedule_id, owner_id, slot, manual, admitted, state, outcome, reason, epoch,
       time_limit_s, end_policy, keep_hours, start_by, workspace_id, compute_id, workspace_name,
       renamed, conversation, launched_at, started_at, ended_at, agent_state, agent_event, agent_at, agent_seen_at,
       branch, branch_pushed, pr_number, pr_url, removal, remove_after, removal_detail, suspension,
       created_at, agent_restarts, agent_owner_starts, agent_owner_start_request, pr_by, publish, publish_detail,
       publish_since, start_commit
  FROM workspace_schedule_runs
 WHERE removal = 'requested'
 ORDER BY created_at, id;

-- name: ListHeldWorkspacesOfSchedule :many
-- The names of an owner's workspaces a schedule's runs made and hold, which its cap counts (#1429):
-- suspended or being suspended now, owed a suspend its run's end recorded and has not carried (due,
-- asked, or refused now and asked again, its agent stopped by nothing meanwhile), or kept running
-- while the removal its run owes is refused for its owner's home and asked again (#1182), its owner
-- not having used it since the run ended; never one being removed or gone. By the owner's index, the schedule by the creator its runs record, its
-- runs by the schedule's index.
SELECT w.name FROM workspaces w
 WHERE w.owner_id = @owner_id AND w.created_by = @created_by
   AND (w.state IN ('suspended', 'suspending')
        OR (w.state NOT IN ('destroying', 'destroyed', 'failed') AND EXISTS (
            SELECT 1 FROM workspace_schedule_runs r
             WHERE r.schedule_id = @schedule_id AND r.workspace_id = w.id
               AND (r.suspension IN ('due', 'requested', 'refused')
                    OR (r.removal IN ('', 'requested') AND w.last_activity_at <= r.ended_at
                        AND (substr(r.removal_detail, 1, 5) = 'home_'
                             OR (r.remove_after <> '' AND r.remove_after <= @now
                                 AND substr(w.removal_refusal, 1, 5) = 'home_')))))))
 ORDER BY w.created_at, w.id;

-- name: CountOpenRunsOfSchedule :one
-- A schedule's runs not yet ended, which a slot it overlaps is skipped for.
SELECT CAST(COUNT(*) AS BIGINT) FROM workspace_schedule_runs
 WHERE schedule_id = @schedule_id AND state <> 'ended';

-- name: CountOpenAdmittedRunsOfOwner :one
-- An owner's admitted runs not yet ended, which the concurrency quota counts.
SELECT CAST(COUNT(*) AS BIGINT) FROM workspace_schedule_runs
 WHERE owner_id = @owner_id AND admitted = 1 AND state <> 'ended';

-- name: ReadScheduleRunStateOfCompute :one
-- The state of schedule_id's run whose workspace's compute is compute_id (#1431), read by the
-- schedule's index.
SELECT state FROM workspace_schedule_runs WHERE schedule_id = @schedule_id AND compute_id = @compute_id;

-- name: ListRunsNowOfOwner :many
-- When each of an owner's runs asked now since a time was recorded, of every outcome, which the
-- minute's rate counts (#1423).
SELECT created_at FROM workspace_schedule_runs
 WHERE owner_id = @owner_id AND manual = 1 AND created_at > @since;

-- name: ListAdmittedRunStartsOfOwner :many
-- When each of an owner's admitted runs since a time began, which the day's quota counts.
SELECT created_at FROM workspace_schedule_runs
 WHERE owner_id = @owner_id AND admitted = 1 AND created_at > @since
 ORDER BY created_at;

-- name: SetWorkspaceScheduleRun :execrows
-- Write a run's mutable facts, fenced on its epoch.
UPDATE workspace_schedule_runs
   SET state = @state, outcome = @outcome, reason = @reason, admitted = @admitted,
       start_by = @start_by, workspace_id = @workspace_id, compute_id = @compute_id,
       launched_at = @launched_at,
       workspace_name = @workspace_name, renamed = @renamed, conversation = @conversation,
       started_at = @started_at, ended_at = @ended_at, agent_state = @agent_state,
       agent_event = @agent_event, agent_at = @agent_at, agent_seen_at = @agent_seen_at,
       branch = @branch, branch_pushed = @branch_pushed, pr_number = @pr_number, pr_url = @pr_url,
       removal = @removal, remove_after = @remove_after, removal_detail = @removal_detail,
       suspension = @suspension, agent_restarts = @agent_restarts, agent_owner_starts = @agent_owner_starts,
       agent_owner_start_request = @agent_owner_start_request, pr_by = @pr_by, publish = @publish,
       publish_detail = @publish_detail, publish_since = @publish_since, start_commit = @start_commit,
       epoch = epoch + 1
 WHERE id = @id AND epoch = @epoch;

-- name: CountProvedHomesOfOwner :one
-- How many of an owner's workspaces in an organisation, removed ones among them, ever proved
-- the conversation's home mounted: none is an owner who never signed in from a workspace.
SELECT CAST(COUNT(*) AS BIGINT) FROM workspaces
 WHERE owner_id = @owner_id AND organisation_id = @organisation_id AND conversation_home <> '';

-- name: CountOpenWorkspacesNamed :one
-- An owner's workspaces in an organisation, not destroyed or failed, that hold a name, which
-- the name index refuses a second of: what a run's workspace name is suffixed past.
SELECT CAST(COUNT(*) AS BIGINT) FROM workspaces
 WHERE organisation = @organisation AND owner = @owner AND name = @name
   AND state NOT IN ('destroyed', 'failed');

-- name: InsertWorkspaceTask :exec
INSERT INTO workspace_tasks (workspace_id, prompt, permission_mode, created_at)
VALUES (@workspace_id, @prompt, @permission_mode, @created_at);

-- name: DeleteWorkspaceTask :exec
-- Drop a workspace's task: its run ended before the workspace ran, so a launch sent after
-- asks nothing.
DELETE FROM workspace_tasks WHERE workspace_id = @workspace_id;

-- name: FenceWorkspaceComputeUnsent :execrows
-- Move a compute's epoch while no launch has claimed it, so a dispatch that read what its
-- launch carries before this is fenced out and reads it again.
UPDATE workspace_computes SET epoch = epoch + 1 WHERE id = @id AND phase = 'placed';

-- name: ReadWorkspaceTask :one
SELECT workspace_id, prompt, permission_mode, created_at
  FROM workspace_tasks WHERE workspace_id = @workspace_id;

-- name: PauseWorkspaceSchedulesOfCredential :many
-- Pause every schedule not deleted that @credential made or last changed, which its revocation names
-- in the revocation's own transaction (#1421): a schedule outlives the grant that made it, so a
-- revoked credential's recurring request stops with it until its owner resumes it by their own
-- hand. One paused already keeps its pause's time and records the revocation too, so its owner
-- reads it before they confirm it.
UPDATE workspace_schedules
   SET paused_at = CASE WHEN paused_at = '' THEN CAST(@paused_at AS TEXT) ELSE paused_at END,
       updated_at = CAST(@paused_at AS TEXT), paused_by_revocation = CAST(@credential AS TEXT),
       paused_by_revocation_at = CAST(@paused_at AS TEXT), epoch = epoch + 1
 WHERE deleted_at = '' AND CAST(@credential AS TEXT) <> ''
   AND (made_by_credential = CAST(@credential AS TEXT) OR changed_by_credential = CAST(@credential AS TEXT))
   AND paused_by_revocation <> CAST(@credential AS TEXT)
RETURNING id;

-- name: PauseWorkspaceSchedulesOfCredentialKind :many
-- Pause every schedule not deleted that any credential of one kind made or last changed, @kind its
-- prefix and a wildcard ('session:%' or 'token:%'): what revoking every session or every token
-- asks (#1421), named by the credential of that kind that last changed it, or else made it.
UPDATE workspace_schedules
   SET paused_at = CASE WHEN paused_at = '' THEN CAST(@paused_at AS TEXT) ELSE paused_at END,
       updated_at = CAST(@paused_at AS TEXT),
       paused_by_revocation = CASE WHEN changed_by_credential LIKE CAST(@kind AS TEXT) THEN changed_by_credential
                                   ELSE made_by_credential END,
       paused_by_revocation_at = CAST(@paused_at AS TEXT), epoch = epoch + 1
 WHERE deleted_at = ''
   AND (made_by_credential LIKE CAST(@kind AS TEXT) OR changed_by_credential LIKE CAST(@kind AS TEXT))
   AND paused_by_revocation NOT LIKE CAST(@kind AS TEXT)
RETURNING id;

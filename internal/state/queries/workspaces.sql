-- Workspaces, their compute leases, generations and views (migration 86, ADR-017).
--
-- Every state change is fenced on the row's epoch and bumps it, so a writer that
-- read an older row is refused rather than overwriting a decision it never saw;
-- internal/alloc reads the rows changed and answers ErrFenced on zero.

-- name: InsertWorkspace :exec
INSERT INTO workspaces
   (id, owner, organisation, repository, name, golden_id, volume, volume_holder, state,
    epoch, current_compute, forked_from, fork_view, branch, created_by, created_at, updated_at,
    owner_id, organisation_id, repository_id, network, ref, clone_state, conversation,
    conversation_resumed, resume_home, reserved_volume_bytes)
VALUES (@id, @owner, @organisation, @repository, @name, @golden_id, @volume, @volume_holder,
        @state, 0, @current_compute, @forked_from, @fork_view, @branch, @created_by,
        @created_at, @updated_at, @owner_id, @organisation_id, @repository_id, @network, @ref,
        @clone_state, @conversation, @conversation_resumed, @resume_home, @reserved_volume_bytes);

-- name: ReadWorkspace :one
SELECT id, owner, organisation, repository, name, golden_id, volume, volume_holder, state,
       epoch, current_compute, request, requested_by, requested_at, forked_from, fork_view,
       branch, recovery, last_activity_at, idle_warned_at, created_by, created_at,
       updated_at, destroyed_at, owner_id, organisation_id, repository_id, network, token_refusal,
       secrets_refusal, request_guarded, removal_refusal, ref, clone_state, clone_refusal,
       conversation, conversation_resumed, checkout_branch, conversation_home, resume_home, home_unsettled,
       home_persist_refusal, request_end_holders, suspend_holders, suspend_ended_holders, recovered_at,
       start_waiting, start_waiting_since, suspend_refusal, egress_closed, egress_closed_since, egress_closed_compute,
       volume_bytes, reserved_volume_bytes, suspension_held
  FROM workspaces WHERE id = @id;

-- name: ListWorkspaces :many
-- Every workspace, newest first, bounded: the open ones always, and the ended
-- ones only when asked.
SELECT id, owner, organisation, repository, name, golden_id, volume, volume_holder, state,
       epoch, current_compute, request, requested_by, requested_at, forked_from, fork_view,
       branch, recovery, last_activity_at, idle_warned_at, created_by, created_at,
       updated_at, destroyed_at, owner_id, organisation_id, repository_id, network, token_refusal,
       secrets_refusal, request_guarded, removal_refusal, ref, clone_state, clone_refusal,
       conversation, conversation_resumed, checkout_branch, conversation_home, resume_home, home_unsettled,
       home_persist_refusal, request_end_holders, suspend_holders, suspend_ended_holders, recovered_at,
       start_waiting, start_waiting_since, suspend_refusal, egress_closed, egress_closed_since, egress_closed_compute,
       volume_bytes, reserved_volume_bytes, suspension_held
  FROM workspaces
 WHERE (CAST(@include_ended AS BIGINT) = 1 OR state NOT IN ('destroyed', 'failed'))
 ORDER BY created_at DESC, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListWorkspacesOfOwner :many
-- One person's workspaces by GitHub's id for them, newest first, bounded: what the
-- edge shows its owner (#517). A row from before the ids were recorded (migration
-- 88) has owner_id 0, which no person's id is, so it is the operator's alone.
SELECT id, owner, organisation, repository, name, golden_id, volume, volume_holder, state,
       epoch, current_compute, request, requested_by, requested_at, forked_from, fork_view,
       branch, recovery, last_activity_at, idle_warned_at, created_by, created_at,
       updated_at, destroyed_at, owner_id, organisation_id, repository_id, network, token_refusal,
       secrets_refusal, request_guarded, removal_refusal, ref, clone_state, clone_refusal,
       conversation, conversation_resumed, checkout_branch, conversation_home, resume_home, home_unsettled,
       home_persist_refusal, request_end_holders, suspend_holders, suspend_ended_holders, recovered_at,
       start_waiting, start_waiting_since, suspend_refusal, egress_closed, egress_closed_since, egress_closed_compute,
       volume_bytes, reserved_volume_bytes, suspension_held
  FROM workspaces
 WHERE owner_id = @owner_id AND owner_id > 0
   AND (CAST(@include_ended AS BIGINT) = 1 OR state NOT IN ('destroyed', 'failed'))
 ORDER BY created_at DESC, id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: ListOpenWorkspaces :many
-- Every open workspace, oldest first, unbounded: the controller's whole work set, which
-- no listing's bound may define.
SELECT id, owner, organisation, repository, name, golden_id, volume, volume_holder, state,
       epoch, current_compute, request, requested_by, requested_at, forked_from, fork_view,
       branch, recovery, last_activity_at, idle_warned_at, created_by, created_at,
       updated_at, destroyed_at, owner_id, organisation_id, repository_id, network, token_refusal,
       secrets_refusal, request_guarded, removal_refusal, ref, clone_state, clone_refusal,
       conversation, conversation_resumed, checkout_branch, conversation_home, resume_home, home_unsettled,
       home_persist_refusal, request_end_holders, suspend_holders, suspend_ended_holders, recovered_at,
       start_waiting, start_waiting_since, suspend_refusal, egress_closed, egress_closed_since, egress_closed_compute,
       volume_bytes, reserved_volume_bytes, suspension_held
  FROM workspaces
 WHERE state NOT IN ('destroyed', 'failed')
 ORDER BY created_at, id;

-- name: CountOpenWorkspacesOfOwner :one
-- By the owner's and the organisation's ids, which the create proved: a login is
-- spelled as the request spelled it, and two spellings of one user are one owner. A
-- row from before the ids were recorded (migration 88) is counted by its logins,
-- folded as GitHub folds them, so an owner at the cap is not given another by an
-- upgrade or by spelling a login otherwise.
SELECT CAST(COUNT(*) AS BIGINT) FROM workspaces
 WHERE state NOT IN ('destroyed', 'failed')
   AND ((organisation_id = @organisation_id AND owner_id = @owner_id)
     OR (owner_id = 0 AND LOWER(organisation) = LOWER(@organisation) AND LOWER(owner) = LOWER(@owner)));

-- name: SetWorkspaceState :execrows
-- Move a workspace, fenced on the epoch it was read at. The request is cleared or
-- kept by the caller, never by this statement's own judgement; a suspend's asking to end
-- the holders of its home (#514 (d)) goes with its request.
UPDATE workspaces
   SET state = @state, current_compute = @current_compute, volume_holder = @volume_holder,
       request = @request, recovery = @recovery, fork_view = @fork_view,
       request_end_holders = CASE WHEN @request = 'suspend' THEN request_end_holders ELSE 0 END,
       updated_at = @updated_at, destroyed_at = @destroyed_at, epoch = epoch + 1
 WHERE id = @id AND epoch = @epoch;

-- name: SetWorkspaceTokenRefusal :execrows
-- Why a running workspace has no repository token (#1001), a closed reason code, or
-- empty once one is delivered. An observation, as an activity is: it moves no epoch,
-- so it never fences a decision a controller read the row for, and it is written only
-- when it changes.
UPDATE workspaces SET token_refusal = @token_refusal
 WHERE id = @id AND token_refusal <> @token_refusal;

-- name: SetWorkspaceSecretsRefusal :execrows
-- Why a running workspace holds none of its secrets (#1008), a closed reason code, or
-- empty once a set is applied. An observation, as the token's refusal is: it moves no
-- epoch, and it is written only when it changes.
UPDATE workspaces SET secrets_refusal = @secrets_refusal
 WHERE id = @id AND secrets_refusal <> @secrets_refusal;

-- name: SetWorkspaceHomePersistRefusal :execrows
-- Why a workspace's home persists none of its directories (#1339), a closed reason code,
-- or empty, no refusal recorded, never a link. An observation, as the secrets' refusal is:
-- it moves no epoch, and it is written only when it changes.
UPDATE workspaces SET home_persist_refusal = @home_persist_refusal
 WHERE id = @id AND home_persist_refusal <> @home_persist_refusal;

-- name: SetWorkspaceClone :execrows
-- What became of a workspace's clone (#1150): its state and a refusal's closed reason
-- code, as its guest said or its host showed. An observation, as a refusal is: it moves
-- no epoch, it is written only when it changes, and only over a clone still pending, so
-- an outcome once recorded is never rewritten by a later, staler answer.
UPDATE workspaces SET clone_state = @clone_state, clone_refusal = @clone_refusal
 WHERE id = @id AND clone_state = 'pending'
   AND (clone_state <> @clone_state OR clone_refusal <> @clone_refusal);

-- name: SetWorkspaceCheckoutBranch :execrows
-- The branch a workspace's guest said its checkout is on (#1037), or empty for none
-- claimed: THE GUEST'S CLAIM, which the caller held to the ref grammar. An observation,
-- as a refusal is: it moves no epoch, and it is written only when it changes.
UPDATE workspaces SET checkout_branch = @checkout_branch
 WHERE id = @id AND checkout_branch <> @checkout_branch;

-- name: SetWorkspaceConversationHome :execrows
-- A launch or fork of the workspace its node accepted carried its owner's home of a
-- backend beside its conversation (#1037), so its agent kept the conversation there. Set
-- once, never cleared or moved, and it moves no epoch.
UPDATE workspaces SET conversation_home = @conversation_home WHERE id = @id AND conversation_home = '';

-- name: SwitchWorkspaceConversation :execrows
-- An owner's new conversation (#1526): the workspace's conversation moved from the one it held to
-- the one its owner's start begins, only while it is running on the compute that start is asked of
-- and still holds the one it held. A new conversation is never a resumed one. It moves no epoch.
UPDATE workspaces SET conversation = @to_conversation, conversation_resumed = 0
 WHERE id = @id AND conversation = @from_conversation AND conversation <> '' AND state = 'running'
   AND current_compute = @compute;

-- name: RestoreWorkspaceConversation :execrows
-- A new conversation put back (#1526): the guest did not say it began it, so the workspace holds
-- again the conversation it held, as its past row kept it (a resumed one or not), only while it
-- still records the new one and runs on the compute its start was asked of: a replacement that
-- took the new one up keeps it. It moves no epoch.
UPDATE workspaces SET conversation = @to_conversation, conversation_resumed = @conversation_resumed
 WHERE id = @id AND conversation = @from_conversation AND current_compute = @compute;

-- name: ReadPastWorkspaceConversation :many
-- One conversation a workspace held before its owner began another (#1526), as its row kept it.
SELECT conversation_resumed FROM workspace_conversations
 WHERE workspace_id = @workspace_id AND conversation = @conversation;

-- name: RecordPastWorkspaceConversation :exec
-- The conversation a workspace held before its owner began another (#1526, migration 152), with the
-- home it was kept in, then.
INSERT INTO workspace_conversations (workspace_id, owner_id, conversation, conversation_home, home_unsettled,
    conversation_resumed, ended_at)
VALUES (@workspace_id, @owner_id, @conversation, @conversation_home, @home_unsettled, @conversation_resumed,
    @ended_at);

-- name: ForgetPastWorkspaceConversation :execrows
-- A past conversation the workspace holds again: its new one was put back (#1526).
DELETE FROM workspace_conversations WHERE workspace_id = @workspace_id AND conversation = @conversation;

-- name: ListOpenPastHoldersOfConversation :many
-- One person's open workspaces that held a conversation before beginning another (#1526): each may
-- still have an agent on it, its guest yet to begin the new one, so the conversation is held by it
-- as by a workspace that holds it now.
SELECT w.id, w.name, w.state FROM workspace_conversations c JOIN workspaces w ON w.id = c.workspace_id
 WHERE c.owner_id = @owner_id AND c.conversation = @conversation
   AND w.state NOT IN ('destroyed', 'failed');

-- name: ReadPastHolderOfConversation :many
-- The newest of one person's workspaces that held a conversation before beginning another (#1526),
-- by GitHub's id for them, or, with kept_only, the newest whose home was proved to keep it then.
SELECT workspace_id, conversation_home, home_unsettled, ended_at FROM workspace_conversations
 WHERE owner_id = @owner_id AND owner_id > 0 AND conversation = @conversation
   AND (CAST(@kept_only AS BIGINT) = 0 OR conversation_home <> '')
 ORDER BY ended_at DESC, workspace_id
 LIMIT 1;

-- name: ListOpenWorkspacesOfConversation :many
-- One person's open workspaces on a conversation, by the partial index migration 109
-- made: the ones that may still have an agent on it (#1037).
SELECT id, name, state FROM workspaces
 WHERE owner_id = @owner_id AND conversation = @conversation AND conversation <> ''
   AND state NOT IN ('destroyed', 'failed');

-- name: ListWorkspacesOfConversation :many
-- The newest of one person's workspaces that were started on a conversation, by GitHub's
-- id for them (#1037), or, with kept_only, the newest that proved it kept the
-- conversation in their home: whatever number of workspaces came before or after it.
-- Nobody's id is 0, so a row from before the ids were recorded is nobody's.
SELECT id, owner, organisation, repository, name, golden_id, volume, volume_holder, state,
       epoch, current_compute, request, requested_by, requested_at, forked_from, fork_view,
       branch, recovery, last_activity_at, idle_warned_at, created_by, created_at,
       updated_at, destroyed_at, owner_id, organisation_id, repository_id, network, token_refusal,
       secrets_refusal, request_guarded, removal_refusal, ref, clone_state, clone_refusal,
       conversation, conversation_resumed, checkout_branch, conversation_home, resume_home, home_unsettled,
       home_persist_refusal, request_end_holders, suspend_holders, suspend_ended_holders, recovered_at,
       start_waiting, start_waiting_since, suspend_refusal, egress_closed, egress_closed_since, egress_closed_compute,
       volume_bytes, reserved_volume_bytes, suspension_held
  FROM workspaces
 WHERE owner_id = @owner_id AND owner_id > 0 AND conversation = @conversation AND conversation <> ''
   AND (CAST(@kept_only AS BIGINT) = 0 OR conversation_home <> '')
 ORDER BY created_at DESC, id
 LIMIT 1;

-- name: RequestWorkspace :execrows
-- Record an explicit request that names a workspace. Only an open workspace with no
-- other request outstanding takes one; the same request again is the same act. Whether
-- a destroy is guarded (#1039) is written with it, and a removal's last refusal is
-- forgotten when a removal is recorded again, as a suspend's is when a suspend is
-- (#1430). Whether a suspend ends the holders of its home (#514 (d)) is written with it
-- too, and a suspend outstanding is asked again only
-- the same way, so a generation being written is asked of its node one way alone.
UPDATE workspaces
   SET request = @request, requested_by = @requested_by, requested_at = @requested_at,
       request_guarded = @request_guarded, request_end_holders = @request_end_holders,
       removal_refusal = CASE WHEN @request = 'destroy' THEN '' ELSE removal_refusal END,
       suspend_refusal = CASE WHEN @request = 'suspend' THEN '' ELSE suspend_refusal END,
       updated_at = @requested_at, epoch = epoch + 1
 WHERE id = @id AND state NOT IN ('destroyed', 'failed')
   AND (request = '' OR (request = @request AND request_end_holders = @request_end_holders));

-- name: RecoverWorkspace :execrows
-- A recovery begun (#1688): the golden its start restores, when it was begun, and the conversation
-- its agent starts on (its own, or a new one billet chose, neither resumed nor kept anywhere yet),
-- written only on the row its writer read and only while it needs recovery, in the transaction
-- that moves it to creating, which moves its epoch. Its checkout's size is forgotten (#516): the
-- recovery's launch claims the checkout again and reads it again, and one a restored ledger still
-- names may have been deleted since, and is created again at whatever size its node creates. What
-- it reserves until then is its writer's (alloc.BeginRecover).
UPDATE workspaces SET golden_id = @golden_id, recovered_at = @recovered_at, conversation = @conversation,
       conversation_resumed = @conversation_resumed, conversation_home = @conversation_home,
       volume_bytes = 0, reserved_volume_bytes = @reserved_volume_bytes
 WHERE id = @id AND epoch = @epoch AND state = 'needs_recovery';

-- name: SetWorkspaceSuspendHolders :execrows
-- The holders of its home the last suspension was refused for, and those it ended at its owner's
-- asking (#514 (d)), the guest's words encoded, empty for none. Written in the transaction that
-- answers the suspension, whose own write moves the epoch.
UPDATE workspaces SET suspend_holders = @suspend_holders, suspend_ended_holders = @suspend_ended_holders
 WHERE id = @id AND (suspend_holders <> @suspend_holders OR suspend_ended_holders <> @suspend_ended_holders);

-- name: ClearWorkspaceStartWaiting :execrows
-- A workspace's start waits on nothing: written in the transaction that begins a resume or a
-- recovery, or that records its start running (#1687's follow-up).
UPDATE workspaces SET start_waiting = '', start_waiting_since = ''
 WHERE id = @id AND (start_waiting <> '' OR start_waiting_since <> '');

-- name: SetWorkspaceStartWaiting :execrows
-- Why a resume its host keeps not attempting waits, and since when, for the workspace's current
-- compute while it resumes (#1687's follow-up), or why a create's start, sent and its answer lost,
-- is held while its VMM runs (#1428). An observation, which decides no transition, so it does not
-- move the epoch.
-- A note already there keeps its time: a restarted controller or node begins its run again, and the
-- resume has waited since the first.
UPDATE workspaces SET start_waiting = @start_waiting,
       start_waiting_since = CASE WHEN start_waiting_since = '' THEN @start_waiting_since
                                  ELSE start_waiting_since END
 WHERE id = @id AND current_compute = @current_compute AND state IN ('creating', 'resuming')
   AND (start_waiting <> @start_waiting OR start_waiting_since = '');

-- name: SetWorkspaceRemovalRefusal :execrows
-- Why a guarded removal was refused when it was carried out (#1039), a closed reason
-- code. Written in the transaction that clears the request, whose own write moves the
-- epoch.
UPDATE workspaces SET removal_refusal = @removal_refusal
 WHERE id = @id AND removal_refusal <> @removal_refusal;

-- name: SetWorkspaceSuspendRefusal :execrows
-- Why a suspend was answered without being carried out (#1430), a closed reason code. Written in
-- the transaction that answers the suspend, whose own write moves the epoch.
UPDATE workspaces SET suspend_refusal = @suspend_refusal
 WHERE id = @id AND suspend_refusal <> @suspend_refusal;

-- name: RecordWorkspaceActivity :execrows
-- When a workspace was last seen doing something. An observation, which decides no
-- transition, so it does not move the epoch.
UPDATE workspaces SET last_activity_at = @at
 WHERE id = @id AND state = 'running' AND last_activity_at < @at;

-- name: MarkWorkspaceIdleWarned :execrows
UPDATE workspaces SET idle_warned_at = @at
 WHERE id = @id AND idle_warned_at = '' AND state = 'running';

-- name: ClearWorkspaceIdleWarning :exec
-- Activity after a warning makes the next idle spell warn again.
UPDATE workspaces SET idle_warned_at = ''
 WHERE id = @id AND idle_warned_at != '' AND last_activity_at > idle_warned_at;

-- name: ListIdleWorkspaces :many
-- The running workspaces nothing has been seen to use since cutoff, and not yet
-- warned. A workspace never seen at all counts from when it was created.
SELECT id, owner, organisation, repository, name, last_activity_at, created_at
  FROM workspaces
 WHERE state = 'running' AND idle_warned_at = ''
   AND CASE WHEN last_activity_at = '' THEN created_at ELSE last_activity_at END < @cutoff
 ORDER BY id
 LIMIT 256;

-- name: InsertWorkspaceCompute :exec
INSERT INTO workspace_computes
   (id, kind, workspace_id, golden_id, generation_id, node, site, provider, store_id,
    vcpu, memory, phase, epoch, created_at)
VALUES (@id, @kind, @workspace_id, @golden_id, @generation_id, @node, @site, @provider,
        @store_id, @vcpu, @memory, @phase, 0, @created_at);

-- name: ReadWorkspaceCompute :one
SELECT id, kind, workspace_id, golden_id, generation_id, node, site, provider, store_id,
       vcpu, memory, phase, epoch, holder_incarnation, created_at, launched_at, stopping_at,
       gone_at, gone_proof, operator, detail
  FROM workspace_computes WHERE id = @id;

-- name: SetWorkspaceComputePhase :execrows
-- Move a compute lease, fenced on its epoch. Its charge ends exactly when phase
-- becomes gone or refused, which internal/alloc writes only with a proof.
UPDATE workspace_computes
   SET phase = @phase, holder_incarnation = @holder_incarnation, launched_at = @launched_at,
       stopping_at = @stopping_at, gone_at = @gone_at, gone_proof = @gone_proof,
       operator = @operator, detail = @detail, epoch = epoch + 1
 WHERE id = @id AND epoch = @epoch;

-- name: ListOpenWorkspaceComputes :many
-- Every compute lease still charged, oldest first.
SELECT id, kind, workspace_id, golden_id, generation_id, node, site, provider, store_id,
       vcpu, memory, phase, epoch, holder_incarnation, created_at, launched_at, stopping_at,
       gone_at, gone_proof, operator, detail
  FROM workspace_computes
 WHERE phase NOT IN ('gone', 'refused')
 ORDER BY created_at, id;

-- name: ListOpenWorkspaceComputeIDsOn :many
-- The compute leases still charged to one host, which its node must never sweep as
-- orphans or adopt as jobs.
SELECT id, kind, phase FROM workspace_computes
 WHERE node = @node AND phase NOT IN ('gone', 'refused')
 ORDER BY id;

-- name: ListWorkspaceComputesOf :many
-- Every compute lease a workspace has had, oldest first.
SELECT id, kind, workspace_id, golden_id, generation_id, node, site, provider, store_id,
       vcpu, memory, phase, epoch, holder_incarnation, created_at, launched_at, stopping_at,
       gone_at, gone_proof, operator, detail
  FROM workspace_computes
 WHERE workspace_id = @workspace_id
 ORDER BY created_at, id;

-- name: CountChargedComputesOfWorkspace :one
SELECT CAST(COUNT(*) AS BIGINT) FROM workspace_computes
 WHERE workspace_id = @workspace_id AND phase NOT IN ('gone', 'refused');

-- name: InsertWorkspaceGeneration :exec
INSERT INTO workspace_generations (id, workspace_id, source_compute, node, store_id, state, created_at)
VALUES (@id, @workspace_id, @source_compute, @node, @store_id, 'writing', @created_at);

-- name: ReadWorkspaceGeneration :one
SELECT id, workspace_id, source_compute, node, store_id, fingerprint, record_digest,
       state_digest, memory_digest, system_snap, volume_snap, state, claimed_by, created_at,
       completed_at, claimed_at, detail, ended_holders
  FROM workspace_generations WHERE id = @id;

-- name: ListWorkspaceGenerations :many
SELECT id, workspace_id, source_compute, node, store_id, fingerprint, record_digest,
       state_digest, memory_digest, system_snap, volume_snap, state, claimed_by, created_at,
       completed_at, claimed_at, detail, ended_holders
  FROM workspace_generations
 WHERE workspace_id = @workspace_id
 ORDER BY created_at, id;

-- name: CompleteWorkspaceGeneration :execrows
-- A generation durably written, with what the suspend captured. Only from writing.
UPDATE workspace_generations
   SET fingerprint = @fingerprint, record_digest = @record_digest, state_digest = @state_digest,
       memory_digest = @memory_digest, system_snap = @system_snap, volume_snap = @volume_snap,
       state = 'complete', completed_at = @completed_at
 WHERE id = @id AND state = 'writing';

-- name: SetWorkspaceGenerationState :execrows
-- Move a generation from exactly the state it was read in.
UPDATE workspace_generations SET state = @to_state, detail = @detail
 WHERE id = @id AND state = @from_state;

-- name: SetWorkspaceGenerationEndedHolders :execrows
-- The holders of its home a generation's suspension ended at its owner's asking (#514 (d)), the
-- guest's words encoded: written once, by the answer that names them, whether the suspension
-- was carried out or undone.
UPDATE workspace_generations SET ended_holders = @ended_holders
 WHERE id = @id AND ended_holders = '';

-- name: ClaimWorkspaceGeneration :execrows
-- Take a generation for one resume, from eligible only. A claim is never undone,
-- and the unique index allows one per workspace, so a generation runs at most once.
UPDATE workspace_generations
   SET state = 'claimed', claimed_by = @claimed_by, claimed_at = @claimed_at
 WHERE id = @id AND state = 'eligible';

-- name: ListWorkspacesHoldingGenerationsOnNode :many
-- The workspaces a node holds a generation of that a registration would strand (#514). One that
-- withdraws suspending (withdrawn: it stops saying it suspends, or registers below the wire that
-- seals one) strands a generation that may still be written or resumed there; a destroying
-- workspace's is discarded only at that wire, wherever it is, so it waits rather than strands.
-- One that moves its backend or site (moved), or says a store other than the one a generation
-- is in (store, empty when it said none), strands every generation of a workspace not ended,
-- whatever its state, since its destroy sends each to that node with its store, which a moved
-- node refuses. A generation's store is its own, recorded when it was written, never the
-- node's, which a registration that could not say one leaves empty.
SELECT DISTINCT g.workspace_id FROM workspace_generations g
  JOIN workspaces w ON w.id = g.workspace_id
 WHERE g.node = @node AND w.state NOT IN ('destroyed', 'failed')
   AND (CAST(@moved AS BIGINT) = 1
        OR (CAST(@store AS TEXT) <> '' AND g.store_id <> '' AND g.store_id <> CAST(@store AS TEXT))
        OR (CAST(@withdrawn AS BIGINT) = 1
            AND g.state IN ('writing', 'complete', 'eligible', 'claimed') AND w.state <> 'destroying'))
 ORDER BY g.workspace_id;

-- name: InvalidateWorkspaceGenerations :execrows
-- Make every generation of a workspace that could still be loaded unloadable: the
-- fence a fallback writes before it moves the volume.
UPDATE workspace_generations SET state = 'invalid', detail = @detail
 WHERE workspace_id = @workspace_id AND state IN ('writing', 'complete', 'eligible');

-- name: InsertWorkspaceView :exec
INSERT INTO workspace_views (id, workspace_id, compute_id, node, store_id, for_workspace, state, created_at)
VALUES (@id, @workspace_id, @compute_id, @node, @store_id, @for_workspace, 'taking', @created_at);

-- name: ReadWorkspaceView :one
SELECT id, workspace_id, compute_id, node, store_id, snap, for_workspace, state, created_at, released_at
  FROM workspace_views WHERE id = @id;

-- name: SetWorkspaceViewState :execrows
UPDATE workspace_views SET state = @to_state, snap = @snap, released_at = @released_at
 WHERE id = @id AND state = @from_state;

-- name: ListOpenWorkspaceViews :many
SELECT id, workspace_id, compute_id, node, store_id, snap, for_workspace, state, created_at, released_at
  FROM workspace_views
 WHERE state IN ('taking', 'ready')
 ORDER BY created_at, id;

-- name: ListWorkspaceNodes :many
-- The hosts a workspace or a golden build may be placed on: in contact, taking
-- work, and saying what they can do with workspaces.
SELECT name, provider, site, total_vcpu, total_memory, wire_version, architectures,
       runs_workspaces, builds_goldens, golden_store, suspends_workspaces, runs_browsers,
       forks_workspaces, own_address
  FROM nodes
 WHERE live = 1 AND drained = 0
 ORDER BY name;

-- name: ListGoldenHolderHosts :many
-- Every host not decommissioned that said it runs workspaces, in contact or not, draining,
-- cordoned or neither, with its provider and golden store: the hosts whose word decides whether
-- no host can restore a golden any more (#1928), since one of its own fingerprint keeps it
-- whether or not it takes work now.
SELECT name, provider, golden_store
  FROM nodes
 WHERE decommissioned_at = '' AND runs_workspaces = 1
 ORDER BY name;

-- name: ListCordonedWorkspaceNodes :many
-- The hosts out of placement for an operator's cordon alone (#1673): in contact, not
-- decommissioned, and with no pool release asked for or sealed, so the cordon is the only
-- reason `drained` is set. A suspend may still be asked of one, since it ends a compute the
-- cordon is waiting on (its suspension stays, which only this host resumes, and the drain
-- names); nothing that adds to it (a launch, a resume, a fork's view) reads this. A node process draining under the cordon is not told apart,
-- and needs not be: a draining process refuses only what starts (internal/node).
SELECT name, provider, site, total_vcpu, total_memory, wire_version, architectures,
       runs_workspaces, builds_goldens, golden_store, suspends_workspaces, runs_browsers,
       forks_workspaces, own_address
  FROM nodes n
 WHERE live = 1 AND cordoned_at != '' AND decommissioned_at = ''
   AND NOT EXISTS (SELECT 1 FROM pool_orders p
                    WHERE (p.node_name = n.name OR 'pool-' || p.order_id = n.name)
                      AND (p.release_requested_at != '' OR p.state IN ('sealed', 'released', 'gone')))
 ORDER BY name;

-- name: RecordNodeWorkspaceCapability :exec
-- What a registration said it can do with workspaces, written in the registration's
-- own transaction, so a re-registration that says less is held to it at once.
UPDATE nodes
   SET runs_workspaces = @runs_workspaces, builds_goldens = @builds_goldens,
       golden_store = @golden_store, suspends_workspaces = @suspends_workspaces,
       forks_workspaces = @forks_workspaces, own_address = @own_address,
       workspace_volume_bytes = @workspace_volume_bytes
 WHERE name = @name;

-- name: ReadNodeWorkspaceVolumeBytes :one
-- The size a node's newest registration says it creates a workspace's checkout at (#516), 0 where
-- it did not say: what a VMM placed on it reserves for a checkout it may create, read in the
-- transaction that places it.
SELECT workspace_volume_bytes FROM nodes WHERE name = @name;

-- name: RecordWorkspaceVolumeBytes :execrows
-- The size a started launch read its workspace's checkout at from its device (#516), recorded as
-- its charge in the transaction that marks the launch's compute running: no VMM after the one
-- that created the checkout changes its size, so it is recorded whenever it differs.
UPDATE workspaces SET volume_bytes = @volume_bytes
 WHERE id = @id AND volume_bytes <> @volume_bytes;


-- name: DeleteNodeFingerprintsFor :exec
-- Every host's fingerprint recorded under one key: a removed golden's own (#1781), which nothing
-- reads again.
DELETE FROM node_fingerprints WHERE image = @image;

-- name: UpsertNodeFingerprint :exec
INSERT INTO node_fingerprints (node, image, fingerprint, node_epoch, observed_at)
VALUES (@node, @image, @fingerprint, @node_epoch, @observed_at)
ON CONFLICT (node, image) DO UPDATE SET
   fingerprint = excluded.fingerprint, node_epoch = excluded.node_epoch,
   observed_at = excluded.observed_at;

-- name: ListNodeFingerprintsFor :many
-- Every host's fingerprint for one image, as of the registration it was asked under.
-- A fingerprint from an earlier registration says nothing about the host now.
SELECT f.node, f.fingerprint
  FROM node_fingerprints f JOIN nodes n ON n.name = f.node AND n.epoch = f.node_epoch
 WHERE f.image = @image
 ORDER BY f.node;

-- name: ReadNodeDecommissionedAt :one
-- When an operator took one host out of the fleet, or '' while it is a member: the
-- one case an operator may assert a workspace compute there is gone.
SELECT decommissioned_at FROM nodes WHERE name = @name;

-- name: RecordWorkspaceDispatch :exec
-- That a start of a workspace's VMM was handed to a host, recorded once and never
-- cleared (migration 96): only its absence proves no checkout was ever claimed. A start
-- is handed over only at the store's wire, so it is store-checked; an earlier row,
-- unchecked, is kept.
INSERT INTO workspace_dispatches (workspace_id, first_at, store_checked)
VALUES (@workspace_id, @first_at, 1)
ON CONFLICT (workspace_id) DO NOTHING;

-- name: ReadWorkspaceDispatch :one
-- Whether a start of a workspace's VMM was ever handed to a host, and whether every
-- one was store-checked.
SELECT first_at, store_checked FROM workspace_dispatches WHERE workspace_id = @workspace_id;

-- name: InsertWorkspaceDestroyProof :exec
-- The proof a workspace's destroy was settled on, written in the transaction that ends
-- it.
INSERT INTO workspace_destroy_proofs (workspace_id, proof, lost_store, recorded_at)
VALUES (@workspace_id, @proof, @lost_store, @recorded_at);

-- name: ReadWorkspaceDestroyProof :one
-- What a destroyed workspace's storage was settled on.
SELECT proof, lost_store, recorded_at FROM workspace_destroy_proofs WHERE workspace_id = @workspace_id;

-- name: ListWorkspaceComputeStores :many
-- Every store a workspace's VMMs were placed on.
SELECT DISTINCT store_id FROM workspace_computes
 WHERE workspace_id = @workspace_id AND store_id <> ''
 ORDER BY store_id;

-- name: InsertLostWorkspaceStore :exec
-- An operator's acknowledgement that a store is gone for good.
INSERT INTO lost_workspace_stores (id, store_id, reason, acknowledged_by, acknowledged_at)
VALUES (@id, @store_id, @reason, @acknowledged_by, @acknowledged_at);

-- name: ReadOpenLostWorkspaceStore :one
-- A store's acknowledgement no registration has ended since.
SELECT id, store_id, reason, acknowledged_by, acknowledged_at FROM lost_workspace_stores
 WHERE store_id = @store_id AND ended_at = '';

-- name: EndLostWorkspaceStores :execrows
-- A registration naming a store ends its open acknowledgement, in the registration's own
-- transaction.
UPDATE lost_workspace_stores SET ended_at = @ended_at, ended_by = @ended_by
 WHERE store_id = @store_id AND ended_at = '';

-- name: CountStoreMembers :one
-- How many hosts not decommissioned, live or not, drained or not, are on a store: one
-- that says so, or one a workspace's VMM was ever placed on there that now says no store
-- at all (a failed probe of its store registers none). One that says another store
-- left this one.
SELECT CAST(COUNT(*) AS BIGINT) FROM nodes n
 WHERE n.decommissioned_at = ''
   AND (n.golden_store = @store_id
        OR (n.golden_store = ''
            AND EXISTS (SELECT 1 FROM workspace_computes c WHERE c.node = n.name AND c.store_id = @store_id)));

-- name: ListStoreHosts :many
-- The hosts in contact that say they are on a store, drained or not: any of them can
-- discard a checkout in it once every VMM that held it is proved gone.
SELECT name, wire_version FROM nodes
 WHERE live = 1 AND decommissioned_at = '' AND golden_store = @store_id
 ORDER BY name;

-- name: SetWorkspaceHomeUnsettled :execrows
-- Why the last stop of a VMM of a workspace did not settle its owner's home (#1316), or
-- empty when it did: what its node answered, in the closed set the caller held it to. An
-- observation: it moves no epoch.
UPDATE workspaces SET home_unsettled = @home_unsettled
WHERE id = @id AND home_unsettled <> @home_unsettled;

-- name: SetPastConversationsHomeUnsettled :execrows
-- A stop of a workspace's VMM that did not settle its owner's home marks every conversation the
-- workspace held before its owner began another (#1526): that VMM may yet have written one, and a
-- later clean stop never erases it.
UPDATE workspace_conversations SET home_unsettled = @home_unsettled
 WHERE workspace_id = @workspace_id AND home_unsettled = '';

-- name: SetWorkspaceEgressClosed :execrows
-- That a workspace's node closed it, a closed reason, for the compute it was reported of while that
-- compute is the workspace's current one and charged to the reporting node (#1484). An observation,
-- which decides no transition, so it does not move the epoch. A closure already said of that compute
-- keeps its time, as a waiting start's does.
UPDATE workspaces SET egress_closed = @egress_closed,
       egress_closed_since = CASE WHEN egress_closed_compute = @current_compute AND egress_closed_since <> ''
                                  THEN egress_closed_since ELSE @egress_closed_since END,
       egress_closed_compute = @current_compute
 WHERE current_compute = @current_compute
   AND EXISTS (SELECT 1 FROM workspace_computes c WHERE c.id = @current_compute AND c.node = @node)
   AND (egress_closed <> @egress_closed OR egress_closed_compute <> @current_compute);

-- name: ClearWorkspaceEgressClosed :execrows
-- A workspace's node serves the compute its closure was said of (#1484), reported by the node charged
-- with it: nothing is said any more.
UPDATE workspaces SET egress_closed = '', egress_closed_since = '', egress_closed_compute = ''
 WHERE egress_closed_compute = @current_compute AND egress_closed_compute <> ''
   AND EXISTS (SELECT 1 FROM workspace_computes c WHERE c.id = @current_compute AND c.node = @node);

-- name: SumWorkspaceCharges :one
-- What every open workspace's disks are charged together, or one owner's where by_owner is 1
-- (#516): its checkout's size as its device was read where one was read, else what was reserved for
-- it, and its root's, its golden's disk size as a find read it, each twice while its VMM still holds
-- the snapshots of the suspension it resumed from (suspension_held); and how many are charged a size
-- the ledger cannot tell, either part neither read nor reserved, which no sum may read as none. Open is
-- every workspace not destroyed, whose storage is discarded on proof, nor failed, which never
-- dispatched a VMM that could have made a disk.
SELECT CAST(COALESCE(SUM((CASE WHEN w.volume_bytes > 0 THEN w.volume_bytes ELSE w.reserved_volume_bytes END
                          + COALESCE(g.disk_bytes, 0)) * (1 + w.suspension_held)), 0) AS BIGINT) AS charged,
       CAST(COALESCE(SUM(CASE WHEN (w.volume_bytes = 0 AND w.reserved_volume_bytes = 0)
                               OR COALESCE(g.disk_bytes, 0) = 0 THEN 1 ELSE 0 END), 0) AS BIGINT) AS unknown
  FROM workspaces w LEFT JOIN goldens g ON g.id = w.golden_id
 WHERE w.state NOT IN ('destroyed', 'failed')
   AND (CAST(@by_owner AS BIGINT) = 0 OR w.owner_id = @owner_id);

-- name: ListWorkspacesOfUnknownCharge :many
-- The open workspaces charged a size the ledger cannot tell (#516), oldest first, bounded, and
-- whether it is their root's, their golden's disk not yet read: what a refusal and `billet check`
-- name, so an operator knows which to resume, or which golden's VMM to start.
SELECT w.id, w.name, w.owner, w.state, w.golden_id,
       CAST(CASE WHEN COALESCE(g.disk_bytes, 0) = 0 THEN 1 ELSE 0 END AS BIGINT) AS root_unknown
  FROM workspaces w LEFT JOIN goldens g ON g.id = w.golden_id
 WHERE w.state NOT IN ('destroyed', 'failed')
   AND ((w.volume_bytes = 0 AND w.reserved_volume_bytes = 0) OR COALESCE(g.disk_bytes, 0) = 0)
   AND (CAST(@by_owner AS BIGINT) = 0 OR w.owner_id = @owner_id)
 ORDER BY w.created_at, w.id
 LIMIT CAST(@max_rows AS BIGINT);

-- name: RecheckWorkspaceReservation :exec
-- What is reserved for a creating workspace's checkout, not yet read, held to the node its start is
-- handed to (#516, alloc.recheckReservationTx), in the transaction that hands it over. Never over a
-- size read, which a reservation never overwrites.
UPDATE workspaces SET reserved_volume_bytes = @reserved_volume_bytes
 WHERE id = @id AND state = 'creating' AND volume_bytes = 0;

-- name: ListUnsizedWorkspaceNodes :many
-- The live nodes that run workspaces and said no size they create a checkout at (#516): under a
-- storage limit, every workspace placed on one is refused, which `billet check` names.
SELECT name FROM nodes
 WHERE live = 1 AND runs_workspaces = 1 AND workspace_volume_bytes = 0
 ORDER BY name;

-- name: RecordSuspensionHeld :execrows
-- Whether a find of a workspace's current VMM said it still holds the snapshots of the suspension it
-- resumed from (#516), recorded only of its current VMM and whenever it differs: an observation, which
-- moves no epoch.
UPDATE workspaces SET suspension_held = @suspension_held
 WHERE id = @id AND current_compute = @current_compute AND suspension_held <> @suspension_held;

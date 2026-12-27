-- A workspace compute's CephFS home key, owed its revocation (migration 112, #1157,
-- #1214): written before the control plane authorizes the key, and revoked only once
-- the compute is proved gone.

-- name: InsertComputeHome :exec
-- Records that a compute's key to its owner's home may be given at a place. A row
-- already there is kept as it is: an obligation is never written back to owed once it
-- was revoked, nor its owner changed.
INSERT INTO workspace_compute_homes (compute_id, place, workspace_id, backend, owner_org, owner_user, entity,
                                     state, recorded_at)
VALUES (@compute_id, @place, @workspace_id, @backend, @owner_org, @owner_user, @entity, 'owed', @recorded_at)
ON CONFLICT (compute_id, place) DO NOTHING;

-- name: ListComputeHomes :many
-- Every place a compute's key was recorded as may be given, owed or revoked.
SELECT compute_id, place, workspace_id, backend, owner_org, owner_user, entity, state, recorded_at, revoked_at,
       revoked_by
  FROM workspace_compute_homes
 WHERE compute_id = @compute_id
 ORDER BY place;

-- name: ListOwedClosedComputeHomes :many
-- Every key still owed its revocation whose compute is proved gone: gone or refused,
-- which a compute reaches only on a proof. A key whose compute the ledger does not hold is
-- listed only where its row names no workspace: one the ledger forgot (#1279),
-- recorded in the transaction that read no such compute.
SELECT h.compute_id, h.place, h.workspace_id, h.backend, h.owner_org, h.owner_user, h.entity, h.state,
       h.recorded_at, h.revoked_at, h.revoked_by
  FROM workspace_compute_homes h
  LEFT JOIN workspace_computes c ON c.id = h.compute_id
 WHERE h.state = 'owed' AND (c.phase IN ('gone', 'refused') OR (c.id IS NULL AND h.workspace_id = ''))
 ORDER BY h.recorded_at, h.compute_id, h.place;

-- name: CountOwedComputeHomes :one
-- How many keys are still owed their revocation, whatever their compute's phase: what
-- `billet check` says on the control plane's host.
SELECT CAST(COUNT(*) AS BIGINT)
  FROM workspace_compute_homes
 WHERE state = 'owed';

-- name: MarkComputeHomeRevoked :execrows
-- Records a key proved revoked at its place. Only an owed row moves, so a second proof
-- changes nothing. revoked_by is the operator who revoked it by hand (#1280), empty for
-- the control plane's own revocation.
UPDATE workspace_compute_homes
   SET state = 'revoked', revoked_at = @revoked_at, revoked_by = @revoked_by
 WHERE compute_id = @compute_id AND place = @place AND state = 'owed';

-- name: ReoweComputeHome :execrows
-- Owes a key's revocation again: one recorded revoked that the cluster lists (#1279).
UPDATE workspace_compute_homes
   SET state = 'owed', revoked_at = '', revoked_by = ''
 WHERE compute_id = @compute_id AND place = @place AND entity = @entity AND state = 'revoked';

-- name: ListHomeOwners :many
-- Every owner the ledger holds by GitHub's ids that may have a home (#1279): of a workspace, a
-- compute's key or a home's removal. A home's name is a hash of its owner's ids, so these are what
-- prove which homes are this deployment's.
SELECT organisation_id AS org_id, owner_id AS user_id FROM workspaces WHERE organisation_id > 0 AND owner_id > 0
 UNION
SELECT owner_org AS org_id, owner_user AS user_id FROM workspace_compute_homes
 UNION
SELECT org_id, user_id FROM home_removals WHERE org_id > 0 AND user_id > 0
 ORDER BY 1, 2;

-- name: ListOwedComputeHomes :many
-- Every key still owed its revocation, whatever its compute, with the compute's phase: empty
-- where the ledger holds no such compute (#1280).
SELECT h.compute_id, h.place, h.workspace_id, h.backend, h.owner_org, h.owner_user, h.entity, h.state,
       h.recorded_at, h.revoked_at, h.revoked_by, CAST(COALESCE(c.phase, '') AS TEXT) AS phase
  FROM workspace_compute_homes h
  LEFT JOIN workspace_computes c ON c.id = h.compute_id
 WHERE h.state = 'owed'
 ORDER BY h.recorded_at, h.compute_id, h.place;

-- name: ListSettledComputeHomes :many
-- The keys an operator revoked by hand and had recorded, newest first (#1280).
SELECT compute_id, place, workspace_id, backend, owner_org, owner_user, entity, state, recorded_at, revoked_at,
       revoked_by
  FROM workspace_compute_homes
 WHERE state = 'revoked' AND revoked_by <> ''
 ORDER BY revoked_at DESC, compute_id, place
 LIMIT CAST(@max_rows AS BIGINT);

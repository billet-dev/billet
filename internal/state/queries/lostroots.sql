-- The root disks a lost host left in its store (#2336).

-- name: ListLostRoots :many
-- Every root disk no host's teardown discarded and no host has since proved gone: its compute was released on
-- an operator's assertion (operator_forced), in a store recorded and not acknowledged lost, on Firecracker, whose
-- root disks alone are images of a shared store. held is 1 while
-- something the disk carries may still be wanted, and such a disk is never discarded:
--
-- A WORKSPACE'S, while a suspension's generation it may carry (the compute was its source, resumed it or
-- claimed it) is not finished with. One is finished with once consumed, since none runs twice; once its
-- workspace is destroying or ended, neither of which is ever undone; or, invalid, once a later compute of the
-- workspace is recorded as having run (it runs, or a suspension was taken of it), so its recovery is past. A
-- compute only placed or launching is no such proof. INVALID ALONE IS NOT ENOUGH: a suspend its host's loss
-- cut short is invalid before anybody has decided anything.
--
-- recovering is 1 while the workspace's recovery is asked for and every VMM of it is proved gone, at
-- workspace_epoch: its generations are then given up too, but only once the controller has found nothing that
-- would refuse the recovery, which the ledger cannot say, so the controller decides it.
--
-- THE OWNER'S DECISION, never the discard's end: a store refuses to discard a generation while a root carries
-- it, so a destroy or a recovery waits for this disk, and this disk waiting for them would wait for ever.
--
-- A GOLDEN'S BUILDER'S, until its golden is past its build and its publication. A browser session's carries
-- nothing. A row that cannot be found holds the disk.
SELECT c.id, c.kind, c.workspace_id, c.golden_id, c.node, c.store_id, c.gone_at,
       CAST(COALESCE(d.asked_at, '') AS TEXT) AS asked_at,
       CAST(COALESCE(d.detail, '') AS TEXT) AS detail,
       CAST(COALESCE(d.node, '') AS TEXT) AS asked_node,
       CAST(COALESCE(w.epoch, 0) AS BIGINT) AS workspace_epoch,
       CAST(CASE WHEN w.state = 'needs_recovery' AND w.request = 'recover'
                  AND NOT EXISTS (SELECT 1 FROM workspace_computes o
                                   WHERE o.workspace_id = w.id AND o.phase NOT IN ('gone', 'refused'))
                 THEN 1 ELSE 0 END AS BIGINT) AS recovering,
       CAST(CASE
         WHEN c.kind = 'browser_session' THEN 0
         WHEN c.kind = 'golden_build' THEN
           CASE WHEN EXISTS (SELECT 1 FROM goldens g
                              WHERE g.id = c.golden_id AND g.state NOT IN ('building', 'publishing'))
                THEN 0 ELSE 1 END
         WHEN c.kind = 'workspace' THEN
           CASE WHEN COALESCE(w.state, '') NOT IN ('destroying', 'destroyed', 'failed') AND EXISTS (
                  SELECT 1 FROM workspace_generations n
                   WHERE n.workspace_id = c.workspace_id
                     AND (n.source_compute = c.id OR n.claimed_by = c.id OR n.id = c.generation_id)
                     AND n.state <> 'consumed'
                     AND NOT (n.state = 'invalid'
                              AND EXISTS (SELECT 1 FROM workspace_computes l
                                           WHERE l.workspace_id = c.workspace_id AND l.created_at > c.created_at
                                             AND (l.phase = 'running'
                                                  OR EXISTS (SELECT 1 FROM workspace_generations r
                                                              WHERE r.source_compute = l.id)))))
                THEN 1 ELSE 0 END
         ELSE 1
       END AS BIGINT) AS held
  FROM workspace_computes c
  LEFT JOIN workspaces w ON w.id = c.workspace_id AND c.kind = 'workspace'
  LEFT JOIN workspace_root_discards d ON d.compute_id = c.id
 WHERE c.phase = 'gone' AND c.gone_proof = 'operator_forced' AND c.store_id <> '' AND c.provider = 'firecracker'
   AND COALESCE(d.discarded_at, '') = ''
   AND NOT EXISTS (SELECT 1 FROM lost_workspace_stores s WHERE s.store_id = c.store_id AND s.ended_at = '')
 ORDER BY COALESCE(d.asked_at, ''), c.id;

-- name: ListLostRootGenerations :many
-- The generations a lost root may carry a snapshot of: those its compute was the source of, resumed or claimed.
SELECT n.id FROM workspace_generations n
  JOIN workspace_computes c ON c.workspace_id = n.workspace_id
 WHERE c.id = @compute_id AND c.kind = 'workspace'
   AND (n.source_compute = c.id OR n.claimed_by = c.id OR n.id = c.generation_id)
 ORDER BY n.id;

-- name: NoteLostRootAsked :execrows
-- That a host was asked to discard a lost root and did not prove it gone, and why. Never over one proved gone.
INSERT INTO workspace_root_discards (compute_id, asked_at, node, detail)
VALUES (@compute_id, @asked_at, @node, @detail)
ON CONFLICT (compute_id) DO UPDATE SET asked_at = excluded.asked_at, node = excluded.node, detail = excluded.detail
 WHERE workspace_root_discards.discarded_at = '';

-- name: FinishLostRoot :execrows
-- That node proved a lost root gone from its store: written once, and only for a compute released on an
-- operator's assertion.
INSERT INTO workspace_root_discards (compute_id, asked_at, node, discarded_at)
SELECT c.id, @at, @node, @at FROM workspace_computes c
 WHERE c.id = @compute_id AND c.phase = 'gone' AND c.gone_proof = 'operator_forced' AND c.provider = 'firecracker'
ON CONFLICT (compute_id) DO UPDATE SET asked_at = excluded.asked_at, node = excluded.node,
       discarded_at = excluded.discarded_at, detail = ''
 WHERE workspace_root_discards.discarded_at = '';

-- name: RecordNodeCustodyHash :exec
-- A node process's custody hash as its registration said it (#2345): the first write wins, so nothing
-- said later for the same process replaces it.
INSERT INTO node_custody_hashes (node, incarnation, custody_hash, registered_at)
VALUES (@node, @incarnation, @custody_hash, @registered_at)
ON CONFLICT (node, incarnation) DO NOTHING;

-- name: PruneNodeCustodyHashes :exec
-- A node's registrations' hashes but its newest 64 and those of the proved holders of its open leases
-- (#2345): a hash is read only for a process's own proved claim, and a pruned one only makes a move
-- recorded without one, whose fence is not restored.
DELETE FROM node_custody_hashes
 WHERE node_custody_hashes.node = CAST(@node AS TEXT)
   AND node_custody_hashes.incarnation NOT IN (SELECT kept.incarnation FROM node_custody_hashes kept
                            WHERE kept.node = CAST(@node AS TEXT)
                            ORDER BY kept.registered_at DESC, kept.incarnation DESC
                            LIMIT 64)
   AND node_custody_hashes.incarnation NOT IN (SELECT leases.proved_holder FROM leases
                            WHERE leases.node || '' = CAST(@node AS TEXT)
                              AND leases.phase NOT IN ('done','failed')
                              AND leases.proved_holder <> '');

-- name: ReadProcessCustodyHash :many
-- The custody hash a node process registered with (#2345), none where it is not kept.
SELECT custody_hash FROM node_custody_hashes WHERE node = @node AND incarnation = @incarnation;

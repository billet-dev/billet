-- migration 188: runner_golden_hosts
--
-- WHETHER A NODE'S HOST CAN START A RUNNER FROM A SNAPSHOT AT ALL (#2498). A Firecracker node
-- builds a tier's runner golden wherever it can capture one, and restores a runner from it only
-- where node.firecracker.workspace_network gives the fork's veth an address. On a host without
-- one the golden was built, kept as current for its matching fingerprint, and never restored:
-- every runner there started cold, and a host that could have restored one was given none.
--
-- cold_runners is 1 where the node's newest registration said its host starts every runner
-- cold: no runner golden is built on it, copied to it or named to it, and its copy of one keeps
-- nothing. 0 is a node that did not say so: one that restores them, or one too old to say,
-- which is taken to, as before.
--
-- AND WHO SAID A GOLDEN'S COPY ON A HOST IS GONE. A copy is removed by its host's node, whose
-- provider removes goldens; a host moved to another provider since never can, so the golden was
-- never reclaimed and stayed charged. forgotten_by and forgotten_reason are the operator's word,
-- taken only for such a host, that its copy's files are gone; '' is a copy no operator spoke for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cold_runners INTEGER NOT NULL DEFAULT 0 CHECK (cold_runners IN (0, 1))
-- +billet:end

-- +billet:statement
ALTER TABLE golden_copies ADD COLUMN forgotten_by TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE golden_copies ADD COLUMN forgotten_reason TEXT NOT NULL DEFAULT ''
-- +billet:end

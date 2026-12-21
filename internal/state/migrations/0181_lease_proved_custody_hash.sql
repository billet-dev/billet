-- migration 181: lease_proved_custody_hash
--
-- A PROVED CUSTODY CLAIM'S FENCE SURVIVES A CONTROLLER (#2345), AND ITS ONE WAY OUT IS A PROOF (#2347).
-- A proved claim (#2332, #2340) moves a lease to its claimant, a superseded process of the node, which
-- alone may renew it: the node's current process is answered held_elsewhere. The plane kept that mark
-- in its memory alone, so a restarted or promoted controller let the current process adopt the lease
-- again beside the claimant. `proved_holder` (migration 174) named the claimant and decided nothing;
-- `proved_custody_hash` is the custody hash that claimant registered with, written with it by the
-- proved move, which the plane restores the claimant's fence from at the node's next registration or
-- its claim. And it is the claimant's secret a later process of its host presents to take the lease on
-- (a node holds its state directory's lock for its whole life, so a process that knows an earlier
-- one's secret began after that one ended): the proof the claimant is gone, never a time.
--
-- `node_custody_hashes` is where that hash comes from: each process's custody hash as its registration
-- said it, the one moment the plane trusts a process's word for its own hash, written once (the first
-- write wins) and kept while the process is among its node's newest 64 or the proved holder of an open
-- lease. The plane forgets a superseded process's hash once it holds nothing, and a restarted plane never
-- heard it; a claim's own word for it would let any holder of the node's certificate name another
-- process's hash, and a name is never a proof.
--
-- Empty is not recorded: a lease no proved claim moved, one moved before this migration, or one whose
-- claimant's registration is not kept, whose fence lives in the plane's memory alone, as before.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE leases ADD COLUMN proved_custody_hash TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
CREATE TABLE node_custody_hashes (
	node          TEXT NOT NULL CHECK (node <> ''),
	incarnation   TEXT NOT NULL CHECK (incarnation <> ''),
	custody_hash  TEXT NOT NULL CHECK (custody_hash <> ''),
	registered_at TEXT NOT NULL CHECK (registered_at <> ''),
	PRIMARY KEY (node, incarnation)
) STRICT
-- +billet:end

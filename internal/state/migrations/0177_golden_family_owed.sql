-- migration 177: golden_family_owed
--
-- A FAILED GOLDEN'S FAMILY IS CHARGED AGAINST server.workspaces.max_storage UNTIL ITS RECLAIM IS PROVED (#516
-- stage 4b, ADR-017). A golden that failed after its capture renamed its builder's root into its family
-- holds that disk in the store after its builder is gone, until a reclaim removes it; nothing charged it
-- in between. `family_owed` marks a failed golden whose family is owed a proof of its reclaim: set when a
-- golden fails, and for a golden that failed before this migration only once a listing of its store
-- reports its family still present; cleared only on a reclaim of its family answered by a process of a
-- registration building in its store. A failed golden owing it is charged its disk only once its size was
-- read (more than 0), never as a size the ledger cannot tell: a failed build may never have cloned
-- anything.
--
-- Every golden that failed before it is left owing nothing, so an upgrade charges nothing the sweep already
-- reclaimed, and nothing on a store no host can answer for refuses anything.
--
-- `family_tried_at` is when the golden pass last asked every host of a failed golden's store for its proof
-- and none gave it: the pass takes the least recently tried first, so goldens whose stores no host answers
-- for never hold the rest back, and one the pass's bound cut short keeps its place. The partial index is the
-- order the pass reads them in.
--
-- NO FOREIGN KEYS, for the reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN family_owed INTEGER NOT NULL DEFAULT 0 CHECK (family_owed IN (0, 1))
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN family_tried_at TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
CREATE INDEX goldens_family_owed_idx ON goldens(family_tried_at, created_at, id)
 WHERE state = 'failed' AND family_owed = 1
-- +billet:end

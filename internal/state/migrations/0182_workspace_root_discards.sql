-- migration 182: workspace_root_discards
--
-- A LOST HOST'S ROOT DISKS ARE OWED THEIR DISCARD UNTIL A HOST OF THEIR STORE PROVES THEM GONE (#2336).
-- A workspace compute released on an operator's assertion (gone_proof operator_forced) is one whose own
-- host never tore it down, so its root disk, a clone in the shared store, stays there and nothing else
-- names it. Which are owed is read from the computes themselves, so one released before this migration is
-- owed too, with nothing rewritten; this table holds only what became of each: when a host was last asked
-- (asked_at), what stood in the way in billet's words (detail), and when a host proved the disk gone
-- (discarded_at, empty until then, and written once).
--
-- A TABLE OF ITS OWN, not columns of workspace_computes: a compute's row is moved by its own state
-- machine, and this moves after that has ended.
--
-- THE COMPUTES ASSERTED GONE ARE INDEXED BY THAT ALONE: the controller asks for them on every pass, and the ledger
-- keeps every compute there ever was.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE workspace_root_discards (
	compute_id   TEXT PRIMARY KEY NOT NULL CHECK (compute_id <> ''),
	asked_at     TEXT NOT NULL CHECK (asked_at <> ''),
	node         TEXT NOT NULL DEFAULT '',
	discarded_at TEXT NOT NULL DEFAULT '',
	detail       TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_computes_forced_idx ON workspace_computes(id)
	WHERE gone_proof = 'operator_forced'
-- +billet:end

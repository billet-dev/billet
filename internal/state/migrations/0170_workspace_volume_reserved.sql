-- migration 170: workspace_volume_reserved
--
-- A CHECKOUT IS RESERVED BEFORE IT EXISTS (#516, ADR-017). A workspace's checkout is charged the
-- size its device was read at (migration 169), which is known only once a VMM has created it, so a
-- create, a fork or a recovery would otherwise be admitted against a sum that does not yet hold
-- what it is about to write. `reserved_volume_bytes` is what the transaction that places the VMM
-- that may create the checkout reserves for it: the size the placed node's registration says it
-- creates a checkout at, or for a recovery the most of that, what was read and what was reserved
-- before, only where its node's size and one of the two before are known. It is kept apart from
-- `volume_bytes`, the proved size, which a reservation never overwrites, since a figure read
-- before a checkout exists is not what it will be. A workspace's charge is its proved size where
-- one was read, else its reservation, else a size the ledger cannot tell. 0 is none reserved,
-- never a reservation of nothing.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN reserved_volume_bytes INTEGER NOT NULL DEFAULT 0 CHECK (reserved_volume_bytes >= 0)
-- +billet:end

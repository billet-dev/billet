-- migration 169: workspace_volume_bytes
--
-- A WORKSPACE'S CHECKOUT IS CHARGED AT THE SIZE IT IS CREATED AT (#516, ADR-017). Storage is
-- admitted apart from compute: a suspension releases a workspace's compute and keeps its disks, so
-- what a workspace holds of its store is charged by itself, and only a charge the ledger records can
-- be admitted against. A checkout is an RBD image in its site's store, created at its size by the
-- first node that claims it and never resized, and RBD allocates only what is written, so its size
-- is the ceiling of what it may come to hold, and the charge is that ceiling, never what it holds now.
--
-- `nodes.workspace_volume_bytes` is the size a node's newest registration says it creates a
-- workspace's checkout at (its `node.firecracker.workspace_volume`); 0 is a node that did not say,
-- one below the wire that carries it among them.
--
-- `workspaces.volume_bytes` is the size its checkout is charged at: the size a started launch or
-- fork read it at from its device, recorded in the transaction that marks that start's compute
-- running, since the checkout is created by whichever VMM first claims it, at that node's size then,
-- and never resized. 0 is a charge the ledger cannot tell, a workspace not started since this
-- migration or started on a node too old to read it; it is never read as none, and a size is never
-- guessed for it.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE nodes ADD COLUMN workspace_volume_bytes INTEGER NOT NULL DEFAULT 0 CHECK (workspace_volume_bytes >= 0)
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN volume_bytes INTEGER NOT NULL DEFAULT 0 CHECK (volume_bytes >= 0)
-- +billet:end

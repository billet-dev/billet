-- migration 139: node_cordon
--
-- AN OPERATOR'S CORDON OF ONE HOST, WHICH THE LEDGER HOLDS (#1673). `billet drain --node` takes
-- a host out of placement for every lease kind before anything waits, and only `billet resume
-- --node` puts it back: cordoned_at is when, and cordon_actor who, empty for a host nobody
-- cordoned, which every row from before this migration reads as. A cordon is held through
-- `drained`, the column every placement read already honours, and the registration upsert keeps
-- `drained` set while cordoned_at is, so a node process restarting mid-drain is not placed on
-- again, which is what the draining process's own mark (MarkNodeDraining) could not promise. A
-- proved decommission clears the cordon with the rest of the host's membership: a host that
-- registers again afterwards is a new member. A forced one keeps it.
--
-- A CORDONED HOST IS CALLED DRAINED ONLY ON ITS OWN PROOF, never the ledger's word alone. The
-- plane asks a cordoned host the ledger holds nothing on what it runs, as it asks a pool host
-- whose release waits (migration 80), and each empty answer extends a continuous run kept here:
-- cordon_clear_epoch and cordon_clear_dispatch are the fence it was taken under,
-- cordon_clear_since when its first answer was recorded and cordon_clear_observed_at when its
-- latest was asked, empty when there is no run. A run proves the host runs nothing once the two
-- span the absence grace under the host's current fence; an answer that is not empty, or not an
-- answer, or taken under another fence, ends it.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordoned_at TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordon_actor TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordon_clear_epoch INTEGER NOT NULL DEFAULT 0 CHECK (cordon_clear_epoch >= 0)
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordon_clear_dispatch INTEGER NOT NULL DEFAULT 0 CHECK (cordon_clear_dispatch >= 0)
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordon_clear_since TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordon_clear_observed_at TEXT NOT NULL DEFAULT ''
-- +billet:end

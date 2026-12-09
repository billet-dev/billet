-- migration 136: node_cordon
--
-- AN OPERATOR'S CORDON OF ONE HOST, WHICH THE LEDGER HOLDS (#1673). `billet drain --node` takes
-- a host out of placement for every lease kind before anything waits, and only `billet resume
-- --node` puts it back: cordoned_at is when, and cordon_actor who, empty for a host nobody
-- cordoned, which every row from before this migration reads as. A cordon is held through
-- `drained`, the column every placement read already honours, and the registration upsert keeps
-- `drained` set while cordoned_at is, so a node process restarting mid-drain is not placed on
-- again, which is what the draining process's own mark (MarkNodeDraining) could not promise. A
-- decommission clears the cordon with the rest of the host's membership: a host that registers
-- again afterwards is a new member.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordoned_at TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordon_actor TEXT NOT NULL DEFAULT ''
-- +billet:end

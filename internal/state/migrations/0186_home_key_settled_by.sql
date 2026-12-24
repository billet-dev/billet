-- migration 186: home_key_settled_by
--
-- A CEPHFS HOME'S KEY REVOKED BY HAND NAMES WHO SAID SO (#1280). The control plane revokes an owed key itself where it
-- still reaches the place the key was given (migration 112). A key given at a cluster, volume or group its homes have
-- since left is held owed, and nothing the controller does can ever prove it gone. An operator revokes such a key there
-- by hand and has it recorded with `billet workspaces homes settle-key`, which records it only once that cluster, by its own
-- fsid, answers that the key does not exist, and only for a compute proved gone.
--
-- revoked_by is that operator, and empty for a key the control plane revoked, and for one still owed. A key owed again
-- (#1279) is owed as if nobody had settled it.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspace_compute_homes ADD COLUMN revoked_by TEXT NOT NULL DEFAULT ''
-- +billet:end

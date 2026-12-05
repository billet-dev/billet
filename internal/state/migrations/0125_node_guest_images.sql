-- migration 125: node_guest_images
--
-- WHICH GUEST IMAGES A FIRECRACKER NODE SAID IT CAN BOOT (#1544). A pool host registers
-- before its image unit has imported the guest image (that import waits for the node's
-- first accepted registration, which records what its control plane accepts, #584), and a
-- registered node used to be placed every tier's work at once: each launch failed with
-- no generation proved to boot, was held until its compute was confirmed gone, and its
-- job was assigned again, for the forty minutes the import took on an m8id.xlarge.
--
-- guest_images is the sorted, comma-joined list of the images, of those its control plane
-- asked about, the node's newest registration said it holds a generation of that passed
-- verification for its guest contract; guest_images_known is 1 when that registration
-- said, at the wire that carries it (nodeapi.VersionGuestImages), and 0 when it did not:
-- a node too old to say, one not registered since this migration, or a first
-- registration, which does not know its plane's wire yet. A tier's `<name>@verified` is
-- placed only on a node at that wire that said name, and on a node below it as before.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE nodes ADD COLUMN guest_images TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN guest_images_known INTEGER NOT NULL DEFAULT 0 CHECK (guest_images_known IN (0, 1))
-- +billet:end

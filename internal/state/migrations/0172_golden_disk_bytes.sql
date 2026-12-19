-- migration 172: golden_disk_bytes
--
-- A WORKSPACE'S ROOT IS CHARGED AT ITS GOLDEN'S DISK SIZE (#516, ADR-017). A workspace's root disk
-- is a clone of its golden's disk, which a restore never resizes, so what it may come to hold is that
-- disk's size, the same for every workspace of the golden, suspended ones included: a suspension
-- renames its root, and its resume renames it back. `disk_bytes` is that size as a find read it from
-- the device a VMM holds as its root, a running workspace's restored from the golden or the build's
-- that made it at its capture, recorded as an observation only where it is more than was read before,
-- since a golden's disk never changes and a smaller read is no truer. 0 is a size the ledger cannot tell,
-- a golden none of whose VMMs has been read since this migration; it is never read as none, and a
-- workspace of such a golden is charged a size the ledger cannot tell. Not `root_bytes`, which is
-- what a runner golden's builder was launched at, 0 for the image's own size.
--
-- `workspaces.suspension_held` is whether a find of the workspace's current VMM last said it still
-- holds the snapshots of the suspension it resumed from: a resume removes them only once its guest
-- runs, and a removal that failed leaves them until the next suspension or teardown finishes it, each
-- able to keep up to its whole disk's blocks while the guest writes over them. While held, the
-- workspace is charged its checkout and its root twice. 0 is none held, or none said.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN disk_bytes INTEGER NOT NULL DEFAULT 0 CHECK (disk_bytes >= 0)
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN suspension_held INTEGER NOT NULL DEFAULT 0 CHECK (suspension_held IN (0, 1))
-- +billet:end

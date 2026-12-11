-- migration 142: golden_disk
--
-- A RUNNER GOLDEN'S ROOT IS BUILT AT ITS TIER'S DISK (#1895). A runner's fork runs on its
-- golden's root, which a restore cannot resize, so a tier that sets `disk:` can start from a
-- snapshot only once its golden's builder was launched at that disk: its root cloned at that
-- capacity and its filesystem grown before the guest booted, as a cold launch's is, and every
-- fork's clone of the golden's disk carrying it.
--
-- root_bytes is the root's size in bytes the golden's builder was launched at; 0 is none, the image's
-- own size, which every golden recorded before this migration was built at. A runner golden is
-- restored for its tier only where this is the tier's disk, as its vCPU and memory are.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN root_bytes INTEGER NOT NULL DEFAULT 0 CHECK (root_bytes >= 0)
-- +billet:end

-- migration 166: context_blob_attempt
--
-- WHEN A VERSION'S OBJECT LAST FAILED TO BE DELETED (#1186). The controller's sweep of browser
-- contexts' objects lists a batch of versions whose objects nothing needs and records each gone only
-- on its store's proof. Listed oldest first alone, a version whose delete keeps failing (a key the
-- store refuses, a permission removed) stays first, and a batch made wholly of such versions is all
-- every later sweep asks about, so the objects behind them are never removed. The sweep stamps a
-- failed delete here and lists those never stamped first, then the least recently stamped, so a
-- failing version goes behind the others and is still asked again once nothing else waits; and a
-- version stamped and not gone is one the sweep cannot remove, which a gauge counts.
--
-- '' is never failed, or failed before this migration. Written by the sweep alone, never cleared:
-- a version proved gone is no longer listed.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE browser_context_versions ADD COLUMN blob_attempt_failed_at TEXT NOT NULL DEFAULT ''
-- +billet:end

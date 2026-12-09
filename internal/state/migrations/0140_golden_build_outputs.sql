-- migration 140: golden_build_outputs
--
-- WHAT AN UNFIT GOLDEN BUILD SAID, kept beside its failure so an application's owner can read why
-- their build failed: the last bytes of the build's own transcript (its steps, what the programs
-- it ran wrote to their error streams, and its warm-up's output, as the warm-up's journal held
-- it), as the build's guest answered them at its hold (nodeapi.GoldenHold.Output). It is the
-- guest's word: text within 8 KiB with no control character but a newline and a tab, scrubbed of
-- every token the build was delivered and withheld whole where it could carry one, shown
-- labelled as the guest's and never decided from. One row a golden, written in the transaction
-- that fails it, the first kept; a golden that failed for anything but its hold, or whose node
-- said nothing, has none. A golden's row is never removed, and neither is this one.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE golden_build_outputs (
    golden_id TEXT PRIMARY KEY NOT NULL,
    output TEXT NOT NULL CHECK (length(output) <= 8192),
    recorded_at TEXT NOT NULL
) STRICT
-- +billet:end

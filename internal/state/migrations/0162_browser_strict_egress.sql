-- migration 162: browser_strict_egress
--
-- STRICT EGRESS, PER CONTEXT (#1565). An application may mark a browser context strict: its
-- sessions leave only from the context's pin, the address its first measured session left from,
-- and a session seen from another address, or not measured at all, is refused before its guest's
-- egress opens, never run elsewhere.
--
-- browser_contexts gains strict_egress, egress_pin and egress_pinned_at: the pin is set once, in
-- the transaction that records a strict context's session's measured address and only where it is
-- still empty, so two first sessions seen from two addresses pin one and refuse the other; it is
-- cleared only by the application, audited (DELETE .../egress), never by billet. Changing them
-- moves no epoch: a save in flight is fenced on its epoch, and strictness is not what it saves.
--
-- browser_sessions gains strict_egress: whether its context was strict when it was placed, which
-- its placement (only on hosts last measured at the pin) and its start (refused on a probe not
-- answered matching) are held to.
--
-- The audit's new kind, context_egress_changed, is left out of an application's show by a term of
-- ListApplicationEvents' own beside migration 125's NOT IN, which its partial index still serves:
-- no index over the audit is made again, which on a busy deployment would read every minute's
-- record of every key at the open.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE browser_contexts ADD COLUMN strict_egress INTEGER NOT NULL DEFAULT 0 CHECK (strict_egress IN (0, 1))
-- +billet:end

-- +billet:statement
ALTER TABLE browser_contexts ADD COLUMN egress_pin TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE browser_contexts ADD COLUMN egress_pinned_at TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE browser_sessions ADD COLUMN strict_egress INTEGER NOT NULL DEFAULT 0 CHECK (strict_egress IN (0, 1))
-- +billet:end

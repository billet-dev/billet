-- migration 186: golden_passkeys
--
-- WHETHER A BROWSER GOLDEN'S CHROME REFUSES PASSKEYS (#2452). A session's Chrome refuses every passkey request
-- by a filter of its own, since the dialog it would open instead is in no live view and takes the clicks and
-- keys meant for the page. A later Chrome could stop honouring the filter without an error, and a Firecracker
-- golden's build never starts Chrome, so the first session started from a golden asks its engine, and what it
-- answered is kept here: every fork of a golden runs the same Chrome. 'refused' and 'not_refused' are the
-- check's; 'engine_too_old', an engine that cannot be asked. '' is could-not-tell: never asked, or not
-- answered, which refuses nothing and is asked again.
--
-- passkeys_product is the Chrome that answered, "Chrome/<build>", empty where passkeys is. Both are
-- written from '' to a word and never between two, and go back to '' only when an operator has the golden asked
-- again, which moves passkeys_round: a start records only an answer asked for in the round the golden is in.
--
-- browser_sessions gains passkeys_not_refused: whether its golden was recorded 'not_refused' when it began
-- running, the start that found it among them. Such a session is given no live view; one that ran before is, since a
-- person may be halfway through signing in. Kept by the ledger's order, never by comparing two controllers' clocks.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN passkeys TEXT NOT NULL DEFAULT '' CHECK (passkeys IN ('', 'refused', 'not_refused', 'engine_too_old'))
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN passkeys_product TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN passkeys_round INTEGER NOT NULL DEFAULT 0
-- +billet:end

-- +billet:statement
ALTER TABLE browser_sessions ADD COLUMN passkeys_not_refused INTEGER NOT NULL DEFAULT 0 CHECK (passkeys_not_refused IN (0, 1))
-- +billet:end

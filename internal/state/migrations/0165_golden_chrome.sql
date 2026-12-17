-- migration 165: golden_chrome
--
-- WHAT A BROWSER GOLDEN'S BUILDER SAID OF CHROME'S DIRECTORY (#1109). GitHub's template leaves
-- /opt writable by every account, so a browser golden's build checks, at its hold, that Chrome's
-- directory is the one its image's completion said, and a build that is not answers unfit and is
-- never captured. What the builder said is recorded on the golden as the guest's word, never as
-- billet's proof: 'verified', its guest said it matched the digest its node gave; 'unverified',
-- its node gave none (a generation whose completion said none, or an older node or guest, which
-- checks nothing). '' is not said: a golden that is no browser golden, a browser golden recorded
-- before this migration, or one whose backend has no hold that checks it.
--
-- Written once, from '' to a word, never between two: a golden is captured once.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN chrome TEXT NOT NULL DEFAULT '' CHECK (chrome IN ('', 'verified', 'unverified'))
-- +billet:end

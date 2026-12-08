-- migration 133: workspace_suspend_holders
--
-- A SUSPEND ITS OWNER ASKED TO END THE HOLDERS OF THE HOME, AND THE HOLDERS ITS GUEST NAMED
-- (#514 (d)). A suspension is refused while processes hold its owner's home, unless its owner
-- asked for them to be ended: request_end_holders is 1 for such a request, written with every
-- request and meaning something only beside request = 'suspend'; 0, the default, which every row
-- from before this migration reads as, is a suspension refused for its holders. A request asked
-- again while one is outstanding takes only the same flag, so a generation being written is asked
-- of its node the same way on every pass.
--
-- suspend_holders are the holders the last suspension was refused for, a generation's
-- ended_holders the holders its suspension ended at its owner's asking, whether the suspension
-- was then carried out or undone, and suspend_ended_holders the last suspension's, copied from
-- its generation, so a workspace shows them without reading its generations. All three are THE
-- GUEST'S WORDS (workspace.Holders: at most eight named, each a pid, a user, a command and a
-- path, and how many more), encoded as JSON, held to their bounds before they are written and
-- again when they are read, shown labelled as the guest's and decided nothing from. Empty is
-- none. suspend_holders and suspend_ended_holders are written by every abort and every
-- completed suspension, so neither outlives the suspension it names. None moves an epoch of
-- its own.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN request_end_holders INTEGER NOT NULL DEFAULT 0 CHECK (request_end_holders IN (0,1))
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN suspend_holders TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN suspend_ended_holders TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_generations ADD COLUMN ended_holders TEXT NOT NULL DEFAULT ''
-- +billet:end

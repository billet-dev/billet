-- migration 137: workspace_recovered
--
-- A WORKSPACE RECOVERED ONTO ITS OLD CHECKOUT (#1688, ADR-017's fallback). A workspace whose
-- suspension can never resume, or whose VMM ended without one, needs recovery; its owner's
-- recovery starts it again from a current golden with its old checkout volume attached, its
-- process memory and its old system disk lost. recovered_at is when its last recovery was begun,
-- empty for one never recovered, which every row from before this migration reads as. It is what
-- tells a recovery's start from a first one (a fork's start is never asked of a recovered fork,
-- whose view is long gone, and a scheduled run's prompt never rides it again) and what a
-- workspace's show says its repository's setup was not run for. It moves no epoch of its own:
-- it is written in the transaction that moves the workspace to creating.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN recovered_at TEXT NOT NULL DEFAULT ''
-- +billet:end

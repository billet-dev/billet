-- migration 141: workspace_start_waiting
--
-- A START ITS HOST KEEPS NOT ATTEMPTING, SAID (#1687's follow-up). A workspace's start that its
-- host answers as not attempted (a resume without room for its scratch, a host draining) is asked
-- again with a growing interval, and once it has waited past a threshold the control plane records
-- why, and since when, so the workspace's show says what it waits for rather than only resuming.
-- start_waiting is the host's last word, bounded and scrubbed of what the start carried, and
-- start_waiting_since when the first of the run of refusals was seen, both empty for a start not
-- waiting, which every row from before this migration reads as. Written for the workspace's
-- current compute while it is creating or resuming, and cleared by the start that runs; it moves
-- no epoch and decides nothing.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN start_waiting TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN start_waiting_since TEXT NOT NULL DEFAULT ''
-- +billet:end

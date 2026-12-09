-- migration 141: workspace_start_waiting
--
-- A RESUME ITS HOST KEEPS NOT ATTEMPTING, SAID (#1687's follow-up). A workspace's resume that its
-- host answers as not attempted (no room for its scratch, a host taking no work) is asked again with
-- a growing interval, never given up since its generation is that host's alone, and once it has
-- waited past a threshold the control plane records that it waits, and since when, so the
-- workspace's show says so rather than only resuming. start_waiting is billet's words (never the
-- host's, which can name it, and stay in the log), and start_waiting_since when the run of refusals
-- was first seen, kept by a later note for the same resume; both empty for a resume not waiting,
-- which every row from before this migration reads as. Written for the workspace's current compute
-- while it is resuming, and cleared when a resume or a recovery begins and when its start runs; it
-- moves no epoch and decides nothing.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN start_waiting TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN start_waiting_since TEXT NOT NULL DEFAULT ''
-- +billet:end

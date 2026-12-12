-- migration 145: workspace_egress_closed
--
-- A WORKSPACE ITS NODE CLOSED, SAID (#1484). Since #1450 a node closes a workspace whose network
-- rules something else removed and it cannot put back, or whose record of them it cannot read: the
-- workspace reaches nothing until a sweep can serve it again, and is never ended for it. Its node
-- reports which of its workspaces it closed, with why from a closed set, and which it serves; the
-- control plane records the closure here, for the compute it was reported for, and since when, so
-- the workspace's show says it rather than leaving its owner a workspace that suddenly reaches
-- nothing. egress_closed is the closed reason (never the node's words), egress_closed_since when it
-- was first reported for that compute, and egress_closed_compute the compute it is said of: a show
-- reads it only while that compute is the workspace's current one, so a new VMM never inherits it,
-- and a report that the compute is served clears all three. Every row from before this migration
-- reads as nothing said. It moves no epoch and decides nothing.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN egress_closed TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN egress_closed_since TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspaces ADD COLUMN egress_closed_compute TEXT NOT NULL DEFAULT ''
-- +billet:end

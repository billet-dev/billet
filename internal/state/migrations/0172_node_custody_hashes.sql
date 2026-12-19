-- migration 172: node_custody_hashes
--
-- A NODE PROCESS'S CUSTODY HASH OUTLIVES ITS CONTROLLER (#2340). A node process registers with the
-- SHA-256 of a custody secret it keeps on its host (#2332), and a later process of that host proves
-- a lease the first was given is the host's own by presenting the secret. The plane kept the hashes
-- in memory, so a controller restart or a failover lost them, and a predecessor that crashed across
-- one left its jobs unheld. Here each is kept by the node and the incarnation that registered it,
-- written in the registration's own transaction; the lease's holder_incarnation names whose it is.
--
-- hash is the hex SHA-256, never the secret, which never leaves its host. A row is kept while the
-- incarnation is its node's current one or holds an open lease on it (holder_incarnation), and pruned
-- in a registration's transaction otherwise, so the table holds what a claim could still need.
--
-- NO FOREIGN KEYS, for the reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE node_custody_hashes (
    node TEXT NOT NULL CHECK (length(node) > 0),
    incarnation TEXT NOT NULL CHECK (length(incarnation) > 0),
    hash TEXT NOT NULL CHECK (length(hash) = 64),
    recorded_at TEXT NOT NULL,
    PRIMARY KEY (node, incarnation)
) STRICT
-- +billet:end

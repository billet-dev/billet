-- migration 173: lease_launch
--
-- WHICH PROCESS A LEASE WAS LAUNCHED BY, AND ITS CUSTODY HASH, KEPT ONCE (#2340). A node process
-- registers with the SHA-256 of a custody secret it keeps on its host (#2332), and a later process
-- of that host proves a lease the first was given is the host's own by presenting the secret. The
-- plane kept who was given each lease, and each process's hash, in memory, so a controller restart
-- or a failover lost them, and a predecessor that crashed across one left its jobs unheld.
--
-- nodes.custody_hash is the hash the node's current process registered with ('' for none), set at
-- every registration beside its incarnation. leases.launch_incarnation and launch_custody_hash are
-- the process a lease was bound to and its hash, read from that row in Bind's own transaction and
-- written ONCE: holder_incarnation is rewritten on the way into custody or teardown to whichever
-- process is current then, so it does not say whose compute it is, and these do. Only a hash is
-- kept, never the secret, which never leaves its host.
--
-- leases.proved_holder and proved_at are the process a proved claim moved the lease to and when:
-- that process alone may renew it while the plane holds the claim, and no time hands it back, so a
-- claimant that stops leaves the lease charged for an operator. They are what `billet leases` and
-- `billet check` name such a lease by; they decide nothing.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE nodes ADD COLUMN custody_hash text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE leases ADD COLUMN launch_incarnation text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE leases ADD COLUMN launch_custody_hash text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE leases ADD COLUMN proved_holder text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE leases ADD COLUMN proved_at text NOT NULL DEFAULT '';
-- +billet:end

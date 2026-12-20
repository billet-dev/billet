-- migration 175: golden_store_listings
--
-- A GOLDEN'S DISK IS HELD TO server.workspaces.max_storage ONLY ONCE ITS STORE HAS BEEN LISTED BY A HOST
-- THAT SAYS WHAT IT HOLDS (#516 stage 4, ADR-017). A golden still holding its disk in a store counts
-- against the deployment's limit at the size it was read, by its capture, a find of a workspace of it,
-- or its store's listing of its family at wire 135 or newer; a published, retired or removing golden
-- whose disk was never read is a charge that cannot be told, which refuses what the limit judges, but
-- only once a listing of its store made since it was published (or, never published, retired) could
-- not read it. Before that it is
-- not yet held to the limit, as before this migration: a deployment whose controller is upgraded
-- before any host of a store refuses nothing for that store's goldens until one at the wire lists it.
--
-- One row a store: the node whose listing of it was last recorded, and `listed_at`, when that listing
-- was asked, before its answer, so a golden published while it was answered is never one it should
-- have seen. Written in the transaction that records the sizes the listing said, and never removed: a
-- store once listed stays held to the limit.
--
-- NO FOREIGN KEYS, for the reason migration 86 gives.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE golden_store_listings (
	store_id  TEXT PRIMARY KEY CHECK (store_id <> ''),
	node      TEXT NOT NULL CHECK (node <> ''),
	listed_at TEXT NOT NULL CHECK (listed_at <> '')
) STRICT
-- +billet:end

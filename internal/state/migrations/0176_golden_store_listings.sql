-- migration 176: golden_store_listings
--
-- A STORE'S GOLDENS ARE HELD TO server.workspaces.max_storage ONLY ONCE A HOST THAT SAYS WHAT THEY HOLD
-- HAS LISTED IT (#516 stage 4, ADR-017). A golden still holding its disk in a store counts against the
-- deployment's limit at the size it was read, by its capture, a find of a workspace of it, or its store's
-- listing of its family at wire 135 or newer, but only once a host of its store at that wire has listed
-- the store: before that the store's goldens count nothing, as before this migration, so a deployment
-- whose controller is upgraded before any host of a store refuses nothing new for that store.
--
-- `golden_store_listings` is one row a store, written the first time such a listing is recorded and
-- again at each, and never removed: a store once listed stays held to the limit. `node` and `listed_at`
-- say which host's listing was last recorded, and when, for an operator; nothing orders by them.
--
-- `goldens.listing_unread` marks a published, retired or removing golden whose disk was unread when a
-- listing of its store was asked, and still unread once its answer was recorded: the listing should have
-- read it and could not, so it is a charge the ledger cannot tell, which refuses what the limit judges. It
-- is set only for a golden read as such before the listing was asked, never by comparing clocks, so a
-- golden published while a listing is answered waits for the next. Each is written in the transaction
-- that records the sizes the listing said, only from the registration it was asked of while that
-- registration still builds in that store at the wire.
--
-- The index on `goldens.builder_compute` is what a listing's sizes, recorded by each family's builder,
-- are found by.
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

-- +billet:statement
ALTER TABLE goldens ADD COLUMN listing_unread INTEGER NOT NULL DEFAULT 0 CHECK (listing_unread IN (0, 1))
-- +billet:end

-- +billet:statement
CREATE INDEX goldens_builder_compute_idx ON goldens(builder_compute)
-- +billet:end

-- migration 176: golden_store_listings
--
-- The twin of internal/state/migrations/0176_golden_store_listings.sql; the reasoning is there.

-- +billet:statement
CREATE TABLE golden_store_listings (
	store_id  text PRIMARY KEY CHECK (store_id <> ''),
	node      text NOT NULL CHECK (node <> ''),
	listed_at text NOT NULL CHECK (listed_at <> '')
);
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN listing_unread bigint NOT NULL DEFAULT 0 CHECK (listing_unread IN (0, 1));
-- +billet:end

-- +billet:statement
CREATE INDEX goldens_builder_compute_idx ON goldens(builder_compute);
-- +billet:end

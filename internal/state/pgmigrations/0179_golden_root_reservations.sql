-- migration 179: golden_root_reservations
--
-- The twin of internal/state/migrations/0179_golden_root_reservations.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN reserved_bytes bigint NOT NULL DEFAULT 0 CHECK (reserved_bytes >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN root_held bigint NOT NULL DEFAULT 0 CHECK (root_held IN (0, 1));
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN refused_root_bytes bigint NOT NULL DEFAULT 0 CHECK (refused_root_bytes >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN refused_reason text NOT NULL DEFAULT ''
    CHECK (refused_reason IN ('', 'root_over_reservation', 'store_mismatch', 'root_unheld'));
-- +billet:end

-- +billet:statement
CREATE TABLE golden_root_sizes (
	store_id    text NOT NULL CHECK (store_id <> ''),
	generation  text NOT NULL CHECK (generation <> ''),
	image       text NOT NULL CHECK (image <> ''),
	bytes       bigint NOT NULL CHECK (bytes > 0),
	node        text NOT NULL CHECK (node <> ''),
	recorded_at text NOT NULL CHECK (recorded_at <> ''),
	PRIMARY KEY (store_id, generation, image)
);
-- +billet:end

-- +billet:statement
CREATE INDEX golden_root_sizes_image_idx ON golden_root_sizes(store_id, image);
-- +billet:end

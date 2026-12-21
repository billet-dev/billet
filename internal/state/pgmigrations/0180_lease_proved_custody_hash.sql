-- migration 180: lease_proved_custody_hash
--
-- The twin of internal/state/migrations/0180_lease_proved_custody_hash.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE leases ADD COLUMN proved_custody_hash text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
CREATE TABLE node_custody_hashes (
	node          text NOT NULL CHECK (node <> ''),
	incarnation   text NOT NULL CHECK (incarnation <> ''),
	custody_hash  text NOT NULL CHECK (custody_hash <> ''),
	registered_at text NOT NULL CHECK (registered_at <> ''),
	PRIMARY KEY (node, incarnation)
);
-- +billet:end

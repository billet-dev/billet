-- migration 180: lease_proved_custody_hash
--
-- The twin of internal/state/migrations/0180_lease_proved_custody_hash.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE leases ADD COLUMN proved_custody_hash text NOT NULL DEFAULT '';
-- +billet:end

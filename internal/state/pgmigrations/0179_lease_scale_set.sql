-- migration 179: lease_scale_set
--
-- The twin of internal/state/migrations/0179_lease_scale_set.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE leases ADD COLUMN scale_set_id bigint NOT NULL DEFAULT 0 CHECK (scale_set_id >= 0);
-- +billet:end

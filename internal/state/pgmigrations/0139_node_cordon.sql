-- migration 139: node_cordon
--
-- The twin of internal/state/migrations/0139_node_cordon.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordoned_at text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordon_actor text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordon_clear_epoch bigint NOT NULL DEFAULT 0 CHECK (cordon_clear_epoch >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordon_clear_dispatch bigint NOT NULL DEFAULT 0 CHECK (cordon_clear_dispatch >= 0);
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordon_clear_since text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordon_clear_observed_at text NOT NULL DEFAULT '';
-- +billet:end

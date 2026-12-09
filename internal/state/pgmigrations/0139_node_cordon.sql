-- migration 136: node_cordon
--
-- The twin of internal/state/migrations/0136_node_cordon.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordoned_at text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN cordon_actor text NOT NULL DEFAULT '';
-- +billet:end

-- migration 125: node_guest_images
--
-- The twin of internal/state/migrations/0125_node_guest_images.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE nodes ADD COLUMN guest_images text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE nodes ADD COLUMN guest_images_known bigint NOT NULL DEFAULT 0 CHECK (guest_images_known IN (0, 1));
-- +billet:end

-- migration 187: home_key_settled_by (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the column is for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
ALTER TABLE workspace_compute_homes ADD COLUMN revoked_by text NOT NULL DEFAULT '';
-- +billet:end

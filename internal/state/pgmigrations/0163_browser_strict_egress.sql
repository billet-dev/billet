-- migration 163: browser_strict_egress (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the columns and the index are for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
ALTER TABLE browser_contexts ADD COLUMN strict_egress bigint NOT NULL DEFAULT 0 CHECK (strict_egress IN (0, 1));
-- +billet:end

-- +billet:statement
ALTER TABLE browser_contexts ADD COLUMN egress_pin text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE browser_contexts ADD COLUMN egress_pinned_at text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE browser_sessions ADD COLUMN strict_egress bigint NOT NULL DEFAULT 0 CHECK (strict_egress IN (0, 1));
-- +billet:end

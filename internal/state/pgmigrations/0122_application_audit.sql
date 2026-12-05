-- migration 122: application audit
--
-- The twin of internal/state/migrations/0122_application_audit.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE application_events ADD COLUMN subject text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE application_events ADD COLUMN source text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE application_events ADD COLUMN key_prefix text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE application_events ADD COLUMN uses bigint NOT NULL DEFAULT 1 CHECK (uses > 0);
-- +billet:end

-- +billet:statement
CREATE INDEX application_events_at_idx ON application_events(at, id);
-- +billet:end

-- migration 125: application audit
--
-- The twin of internal/state/migrations/0125_application_audit.sql; the reasoning is there.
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

-- +billet:statement
DROP INDEX application_events_application_idx;
-- +billet:end

-- +billet:statement
CREATE INDEX application_events_application_at_idx ON application_events(application_id, at, id);
-- +billet:end

-- +billet:statement
CREATE INDEX application_events_kind_idx ON application_events(application_id, kind, at, id);
-- +billet:end

-- +billet:statement
CREATE INDEX application_events_shown_idx ON application_events(application_id, at, id)
 WHERE kind NOT IN ('key_used', 'session_started', 'session_ended', 'session_release_asked', 'context_created',
                    'context_read', 'context_written', 'context_deleted', 'live_view_minted', 'live_view_revoked',
                    'live_view_opened');
-- +billet:end

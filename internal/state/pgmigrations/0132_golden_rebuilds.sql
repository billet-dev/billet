-- migration 132: golden_rebuilds
--
-- The twin of internal/state/migrations/0132_golden_rebuilds.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN rebuild text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
CREATE TABLE golden_rebuilds (
    repository_id bigint PRIMARY KEY NOT NULL CHECK (repository_id > 0),
    scope text NOT NULL,
    head text NOT NULL DEFAULT '',
    head_etag text NOT NULL DEFAULT '',
    head_seen_at text NOT NULL DEFAULT '',
    poll_detail text NOT NULL DEFAULT '',
    queued_commit text NOT NULL DEFAULT '',
    queued_reason text NOT NULL DEFAULT '',
    queued_at text NOT NULL DEFAULT '',
    queued_against text NOT NULL DEFAULT '',
    building_golden text NOT NULL DEFAULT '',
    replaces text NOT NULL DEFAULT '',
    started_at text NOT NULL DEFAULT '',
    last_golden text NOT NULL DEFAULT '',
    last_outcome text NOT NULL DEFAULT '',
    last_detail text NOT NULL DEFAULT '',
    last_at text NOT NULL DEFAULT '',
    failed_head text NOT NULL DEFAULT ''
);
-- +billet:end

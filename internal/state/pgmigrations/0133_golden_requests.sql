-- migration 133: golden_requests
--
-- The twin of internal/state/migrations/0133_golden_requests.sql; the reasoning is there.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE golden_requests (
    id text PRIMARY KEY NOT NULL,
    repository_id bigint NOT NULL CHECK (repository_id > 0),
    scope text NOT NULL,
    organisation_id bigint NOT NULL DEFAULT 0,
    requested_by_id bigint NOT NULL CHECK (requested_by_id > 0),
    requested_by text NOT NULL,
    note text NOT NULL DEFAULT '',
    state text NOT NULL,
    requested_at text NOT NULL,
    image text NOT NULL DEFAULT '',
    vcpu bigint NOT NULL DEFAULT 0,
    memory bigint NOT NULL DEFAULT 0,
    network text NOT NULL DEFAULT '',
    golden_id text NOT NULL DEFAULT '',
    decided_by text NOT NULL DEFAULT '',
    decided_at text NOT NULL DEFAULT '',
    detail text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE UNIQUE INDEX golden_requests_open_idx ON golden_requests(repository_id)
    WHERE state IN ('requested', 'building');
-- +billet:end

-- +billet:statement
CREATE INDEX golden_requests_requester_idx ON golden_requests(requested_by_id, requested_at);
-- +billet:end

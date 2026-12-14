-- migration 155: job_guest_memory (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the table is for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE job_guest_memory (
    lease_id text PRIMARY KEY NOT NULL,
    kept_whole bigint NOT NULL CHECK (kept_whole IN (0, 1)),
    samples bigint NOT NULL CHECK (samples >= 0),
    peak_used_bytes bigint CHECK (peak_used_bytes >= 0),
    peak_total_bytes bigint CHECK (peak_total_bytes > 0),
    CHECK ((peak_used_bytes IS NULL) = (peak_total_bytes IS NULL))
);
-- +billet:end

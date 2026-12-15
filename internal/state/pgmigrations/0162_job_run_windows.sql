-- migration 162: job_run_windows (PostgreSQL)
--
-- The SQLite migration's twin; its prose says what the table is for.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.

-- +billet:statement
CREATE TABLE job_run_windows (
    lease_id text PRIMARY KEY NOT NULL,
    started_at text NOT NULL,
    result_at text NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    readable bigint NOT NULL CHECK (readable IN (0, 1)),
    span_ns bigint CHECK (span_ns >= 0),
    covered_ns bigint CHECK (covered_ns >= 0),
    inner_span_ns bigint CHECK (inner_span_ns >= 0),
    inner_covered_ns bigint CHECK (inner_covered_ns >= 0),
    inner_cpu_us bigint CHECK (inner_cpu_us >= 0),
    CHECK ((readable = 1) = (span_ns IS NOT NULL)),
    CHECK ((span_ns IS NULL) = (covered_ns IS NULL)),
    CHECK (span_ns IS NOT NULL OR inner_span_ns IS NULL),
    CHECK ((inner_span_ns IS NULL) = (inner_covered_ns IS NULL)),
    CHECK ((inner_span_ns IS NULL) = (inner_cpu_us IS NULL))
);
-- +billet:end

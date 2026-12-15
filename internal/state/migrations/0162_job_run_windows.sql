-- migration 162: job_run_windows
--
-- WHAT A JOB'S SERIES SAYS OF ITS RUN, KEPT SMALL BESIDE THE SERIES (#2104), so `billet jobs
-- rightsize` reads a row a run rather than decode each run's whole series, which a cold ledger
-- reads a scattered page at a time (#1016 measured 33 s for a week's series alone).
--
-- One row a lease, for the window it was derived over: started_at and result_at are the job's
-- history's, from GitHub starting it to its result, exactly as job_history holds them, and a
-- row whose window is not its history's any longer is not read. The control plane derives it
-- once the job has a series, a start and a result, by a sweep (`billet jobs run-windows
-- backfill` runs the same pass to its end), from the series as the readers decode it:
-- readable says this binary could place the series on the host's clock, and every figure
-- below is NULL where it could not. span_ns and covered_ns are the window's length and how
-- much of it the series covers; the inner figures are over the whole sample intervals inside
-- the window, from the first such sample to the last (their stretch, how much of it the
-- series covers, and the CPU over it), all three NULL where no whole interval lies inside.
-- The figures judge nothing: how much coverage measures a run is rightsize's rule, read
-- against them, so a change of that rule needs no row derived again. revision is the
-- derivation's (internal/alloc RunWindowRevision): a binary that decodes a series another way,
-- or integrates a window another way, raises it, and a row of an older revision is read as no
-- row at all and derived again.
--
-- NO ROW IS NOT KNOWN, never not measured: a reader without one reads the series. It goes with
-- its series when the series is retired, so it never says a run was measured once its series
-- is no longer kept. It references no other table, so an archive restored from before this
-- migration drops it alone.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE job_run_windows (
    lease_id TEXT PRIMARY KEY NOT NULL,
    started_at TEXT NOT NULL,
    result_at TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0),
    readable INTEGER NOT NULL CHECK (readable IN (0, 1)),
    span_ns INTEGER CHECK (span_ns >= 0),
    covered_ns INTEGER CHECK (covered_ns >= 0),
    inner_span_ns INTEGER CHECK (inner_span_ns >= 0),
    inner_covered_ns INTEGER CHECK (inner_covered_ns >= 0),
    inner_cpu_us INTEGER CHECK (inner_cpu_us >= 0),
    CHECK ((readable = 1) = (span_ns IS NOT NULL)),
    CHECK ((span_ns IS NULL) = (covered_ns IS NULL)),
    CHECK (span_ns IS NOT NULL OR inner_span_ns IS NULL),
    CHECK ((inner_span_ns IS NULL) = (inner_covered_ns IS NULL)),
    CHECK ((inner_span_ns IS NULL) = (inner_cpu_us IS NULL))
) STRICT
-- +billet:end

-- migration 157: job_guest_memory
--
-- A JOB'S GUEST MEMORY PEAK, KEPT SMALL BESIDE ITS REPORT (#1043), so `billet jobs rightsize`
-- reads a row a run rather than decode the head of each run's guest report, which a cold
-- ledger reads a scattered page at a time.
--
-- One row a lease, written once, in the transaction that records the job's guest report when
-- its node derived it (wire 122), or by `billet jobs guest-memory backfill` for a report kept
-- before. Its node, or the backfill, reads it from the report as encoded, by the rules the
-- readers judge a report by: kept_whole says the report is complete (the node accepted the
-- agent's last batch, the report holds every batch it accepted, and the node did not restart),
-- samples is how many samples it holds, and the peak is the sample whose memory in use was the
-- largest fraction of what the VM saw, as its used and total bytes, both NULL where no sample
-- said one. Every number is the guest's own unverified view, which nothing decides from but
-- rightsize's advice, labelled as the guest's.
--
-- NO ROW IS NOT KNOWN, never no peak: a reader without one reads the report's head. It goes
-- with its report when the report's detail is retired. It references no other table, so an
-- archive restored from before this migration drops it alone.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE job_guest_memory (
    lease_id TEXT PRIMARY KEY NOT NULL,
    kept_whole INTEGER NOT NULL CHECK (kept_whole IN (0, 1)),
    samples INTEGER NOT NULL CHECK (samples >= 0),
    peak_used_bytes INTEGER CHECK (peak_used_bytes >= 0),
    peak_total_bytes INTEGER CHECK (peak_total_bytes > 0),
    CHECK ((peak_used_bytes IS NULL) = (peak_total_bytes IS NULL))
) STRICT
-- +billet:end

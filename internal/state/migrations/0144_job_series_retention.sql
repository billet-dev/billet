-- migration 144: job_series_retention
--
-- A JOB'S SERIES IS KEPT LONGER THAN ITS OTHER DETAIL, AND ITS RETIREMENT IS
-- RECORDED APART (#519). The jobs pages read a fortnight of runs, so a job's
-- per-sample series is kept for server.job_series_retention (336 hours by
-- default), thinned as the control plane records it to a point every five
-- seconds (every ten past its first hour), while its destinations, egress
-- report and guest report keep server.job_detail_retention (72 hours), whose
-- retirement no longer deletes a series.
--
-- series_retired_at is when a job's series was deleted past its retention,
-- empty while it is kept, for a job that never had one, and for one whose
-- series an older billet deleted with its other detail (detail_retired_at says
-- when that was). The index serves the retention's delete of a batch's series by
-- the stamp it marked the batch with, as job_history_detail_retired_at does.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE job_history ADD COLUMN series_retired_at TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
CREATE INDEX job_history_series_retired_at ON job_history (series_retired_at)
-- +billet:end

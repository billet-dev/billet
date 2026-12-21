-- migration 177: kept_assignment_ends
--
-- A KEPT ASSIGNMENT GITHUB ENDED STAYS AS A TOMBSTONE, so a redelivery of its assignment cannot keep
-- it again (#1201). A message whose acknowledgement failed is redelivered, and a redelivered
-- assignment of a job a start or a runnerless cancellation had already ended was kept again with a
-- fresh receipt. No message named that job again, so the row never ended, and being fresh it could
-- buy out of turn each pass or push the oldest real row out of the window.
--
-- `ended_at` is when GitHub's word ended the row, '' while it is live. KeepAssignments' primary key
-- conflict (target, scale_set_id, job_id) then refuses a redelivered assignment of an ended job, with
-- no lookup of runners or history. Every reader of a live row reads `ended_at = ''`.
--
-- An ended row is pruned 6 days after its end, on the assumption (unmeasured: how long GitHub
-- redelivers an unacknowledged message is not known) that no redelivery comes later than its job could
-- still be live, 24 hours queued and 5 days running for a self-hosted job
-- (docs.github.com/en/actions/reference/limits, read 2026-12-20). The partial index serves that prune.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE kept_assignments ADD COLUMN ended_at text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
CREATE INDEX kept_assignments_ended_idx ON kept_assignments(ended_at) WHERE ended_at <> '';
-- +billet:end

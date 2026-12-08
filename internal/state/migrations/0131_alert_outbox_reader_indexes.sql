-- migration 131: alert_outbox_reader_indexes
--
-- THE ALERTS A PERSON READS (#537, #519). The control plane's API shows a person the newest
-- notices about jobs they may see, in one pass over the outbox newest first, admitting each row
-- by its job's repository and stopping once the hundred newest notices of theirs are whole, so
-- nothing of another repository's bounds what they are shown. alert_outbox_created_idx serves
-- that pass, newest first a page at a time, without sorting the outbox at every page.
--
-- A notice is one row a destination, and is pruned whole: a settled row is forgotten only once
-- no row of the same notice (rule, lease, condition) is pending or settled since the horizon,
-- so a notice is never kept in a state only some of its destinations held.
-- alert_outbox_notice_idx serves that check, which is otherwise a scan of the outbox for every
-- row the hourly prune looks at, in a write transaction.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE INDEX alert_outbox_created_idx ON alert_outbox(created_at, id)
-- +billet:end

-- +billet:statement
CREATE INDEX alert_outbox_notice_idx ON alert_outbox(rule_name, lease_id, alert_condition)
-- +billet:end

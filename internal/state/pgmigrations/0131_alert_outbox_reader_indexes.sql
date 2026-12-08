-- migration 131: alert_outbox_reader_indexes
--
-- The twin of internal/state/migrations/0131_alert_outbox_reader_indexes.sql; the reasoning is there.
-- +billet:statement
CREATE INDEX alert_outbox_created_idx ON alert_outbox(created_at, id);
-- +billet:end
-- +billet:statement
CREATE INDEX alert_outbox_notice_idx ON alert_outbox(rule_name, lease_id, alert_condition);
-- +billet:end

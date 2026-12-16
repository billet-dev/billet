-- The twin of internal/state/migrations/0166_context_blob_attempt.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE browser_context_versions ADD COLUMN blob_attempt_failed_at text NOT NULL DEFAULT '';
-- +billet:end

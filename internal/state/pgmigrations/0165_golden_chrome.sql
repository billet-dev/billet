-- The twin of internal/state/migrations/0165_golden_chrome.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE goldens ADD COLUMN chrome text NOT NULL DEFAULT '' CHECK (chrome IN ('', 'verified', 'unverified'));
-- +billet:end

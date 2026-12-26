-- migration 188: runner_golden_hosts
--
-- The twin of internal/state/migrations/0188_runner_golden_hosts.sql; the reasoning is there.
-- +billet:statement
ALTER TABLE nodes ADD COLUMN cold_runners bigint NOT NULL DEFAULT 0 CHECK (cold_runners IN (0, 1));
-- +billet:end

-- +billet:statement
ALTER TABLE golden_copies ADD COLUMN forgotten_by text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE golden_copies ADD COLUMN forgotten_reason text NOT NULL DEFAULT '';
-- +billet:end

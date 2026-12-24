-- The twin of internal/state/migrations/0186_golden_passkeys.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN passkeys text NOT NULL DEFAULT '' CHECK (passkeys IN ('', 'refused', 'not_refused', 'engine_too_old'));
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN passkeys_product text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN passkeys_round bigint NOT NULL DEFAULT 0;
-- +billet:end

-- +billet:statement
ALTER TABLE browser_sessions ADD COLUMN passkeys_not_refused bigint NOT NULL DEFAULT 0 CHECK (passkeys_not_refused IN (0, 1));
-- +billet:end

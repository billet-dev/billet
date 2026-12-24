-- The twin of internal/state/migrations/0186_golden_passkeys.sql; the reasoning is there.

-- +billet:statement
ALTER TABLE goldens ADD COLUMN passkeys text NOT NULL DEFAULT '' CHECK (passkeys IN ('', 'refused', 'not_refused', 'engine_too_old'));
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN passkeys_product text NOT NULL DEFAULT '';
-- +billet:end

-- +billet:statement
ALTER TABLE goldens ADD COLUMN passkeys_at text NOT NULL DEFAULT '';
-- +billet:end

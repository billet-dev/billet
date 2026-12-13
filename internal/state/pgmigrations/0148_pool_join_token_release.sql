-- migration 148: pool_join_token_release, for PostgreSQL
--
-- The twin of migrations/0148_pool_join_token_release.sql.
--
-- It carries that file's statements with SQLite's spellings translated and
-- nothing else changed, so the two read side by side. The reasoning lives
-- there rather than being duplicated here.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every PostgreSQL ledger that applied this migration
-- refuses to open.

-- +billet:statement
ALTER TABLE join_tokens ADD COLUMN minted_release text NOT NULL DEFAULT '';
-- +billet:end

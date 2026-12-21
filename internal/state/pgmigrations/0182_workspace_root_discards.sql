-- migration 182: workspace_root_discards
--
-- The twin of internal/state/migrations/0182_workspace_root_discards.sql; the reasoning is there.

-- +billet:statement
CREATE TABLE workspace_root_discards (
	compute_id   text PRIMARY KEY NOT NULL CHECK (compute_id <> ''),
	asked_at     text NOT NULL CHECK (asked_at <> ''),
	node         text NOT NULL DEFAULT '',
	discarded_at text NOT NULL DEFAULT '',
	detail       text NOT NULL DEFAULT ''
);
-- +billet:end

-- +billet:statement
CREATE INDEX workspace_computes_forced_idx ON workspace_computes(id)
	WHERE gone_proof = 'operator_forced';
-- +billet:end

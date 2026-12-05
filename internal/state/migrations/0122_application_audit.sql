-- migration 122: application audit
--
-- AN APPLICATION'S AUDIT (#1029): what was done with its keys, its browser sessions, its
-- contexts and its live views' tokens, by whom and from where, kept for a configured time
-- and read back by a range of time.
--
-- application_events already records what is done to an application (registered, its
-- quotas, its keys made and revoked, its embed origins, its webhook) in the transaction
-- that did it; the audit is that record, extended rather than kept beside it, so one
-- export reads one table. Four columns, each defaulted so every row written before reads
-- as it did:
--
-- subject names what an action was done to, a closed kind and billet's own id: a session,
-- a context, a live view's token, a key, or for a key's use the route's pattern, never the
-- path asked for. source is the network address the edge saw the request come from, a
-- proxy's where one stands in front, and empty for what the controller or an operator did.
-- key_prefix is the listed prefix of the key that acted, kept so a record outlives its
-- key's own retention; never the key. uses counts the actions one row stands for: one for
-- every kind but a key's use and a live view's open, which are one row a minute for each
-- of their tuples, counted, since one row an action would make an anonymous token holder
-- or a busy key a ledger write a request.
--
-- The index on (at, id) serves the export, a range of time read in order across every
-- application, and the retention, which forgets rows by their time in bounded batches.
-- +billet:statement
ALTER TABLE application_events ADD COLUMN subject TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE application_events ADD COLUMN source TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE application_events ADD COLUMN key_prefix TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE application_events ADD COLUMN uses INTEGER NOT NULL DEFAULT 1 CHECK (uses > 0)
-- +billet:end

-- +billet:statement
CREATE INDEX application_events_at_idx ON application_events(at, id)
-- +billet:end

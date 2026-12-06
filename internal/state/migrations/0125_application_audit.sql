-- migration 125: application audit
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
-- Four indexes, each for a read that would otherwise walk an application's whole audit,
-- which a busy key's minutes make the bulk of the table. (at, id) serves the export across
-- every application and the retention, which forgets rows by their time in bounded
-- batches. (application_id, at, id), in place of migration 98's (application_id, at),
-- serves one application's export, in its order with its cursor's tie-break.
-- (application_id, kind, at, id) serves the retention's question of whether a quotas'
-- record is its standing application's latest, a seek rather than a walk of the
-- application's rows inside the writer's transaction. And the partial index of what was
-- done to the application itself, the audit's own kinds left out in the very words
-- ListApplicationEvents reads them with, serves `billet applications show`, which reads
-- an application's newest of those and would otherwise pass every key's use to find them.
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

-- +billet:statement
DROP INDEX application_events_application_idx
-- +billet:end

-- +billet:statement
CREATE INDEX application_events_application_at_idx ON application_events(application_id, at, id)
-- +billet:end

-- +billet:statement
CREATE INDEX application_events_kind_idx ON application_events(application_id, kind, at, id)
-- +billet:end

-- +billet:statement
CREATE INDEX application_events_shown_idx ON application_events(application_id, at, id)
 WHERE kind NOT IN ('key_used', 'session_started', 'session_ended', 'session_release_asked', 'context_created',
                    'context_read', 'context_written', 'context_deleted', 'live_view_minted', 'live_view_revoked',
                    'live_view_opened')
-- +billet:end

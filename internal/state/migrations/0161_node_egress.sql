-- migration 161: node_egress
--
-- A CONTEXT'S SESSION PLACED AT ITS LAST ADDRESS (#1565). A context's last address is the address
-- measured of the session that wrote its READY version; its next session is placed, where it can
-- be, on a host whose sessions leave from that address now, so a site sees it return from where it
-- signed in.
--
-- node_egress is each host's most recently measured address: written in the transaction that
-- records a session's measured address (alloc.RecordSessionEgress), from the host its session's
-- compute was placed on, and replaced only by a later measurement, with the session whose
-- measurement it is (session_id), so an operator can trace it. It is the edge's measurement of a
-- run, trusted as that session's own address is (the host chooses the route the probe leaves by),
-- and decides only which admitted host a context's session prefers: a host none of whose sessions
-- was measured has no row. One row a host, read at a session's placement; a decommissioned host's
-- row is never read.
--
-- browser_sessions gains egress_preference: what became of its context's last address at its
-- placement, a closed word (empty for a session that had none to prefer), recorded once; a session
-- placed before this migration says not_recorded, never that it had none to prefer.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE node_egress (
    node TEXT PRIMARY KEY NOT NULL,
    address TEXT NOT NULL,
    measured_at TEXT NOT NULL,
    session_id TEXT NOT NULL
) STRICT
-- +billet:end

-- +billet:statement
ALTER TABLE browser_sessions ADD COLUMN egress_preference TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
UPDATE browser_sessions SET egress_preference = 'not_recorded'
-- +billet:end

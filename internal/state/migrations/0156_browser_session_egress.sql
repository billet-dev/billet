-- migration 156: browser_session_egress
--
-- THE ADDRESS A BROWSER SESSION'S TRAFFIC LEAVES FROM, MEASURED (#1565). As a session starts,
-- its node dials the edge's probe from the session's own network namespace before its guest
-- exists, presenting the probe this row holds, and the edge records the source address it saw.
-- So a session's address is billet's own measurement of that run, never a node's or a guest's
-- word.
--
-- One row a session, made by the controller before it first asks the session's start, with a
-- probe of 256 random bits. Its only power is to record this session's address once, within an
-- hour, so it is kept as it is sent (in the ledger and its backups), and a start asked again
-- sends the same one. address is '' until the edge
-- records a public address it saw, with measured_at; it is written once, and only within an
-- hour of the row's making. A row with no address is a session whose address is unknown: no
-- probe was asked of its node, or none arrived.
--
-- Forgotten seven days after its session ends, by the controller's hourly retention, as the
-- session's hosts are. It references no other table: an archive restored from before this
-- migration drops it alone.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE browser_session_egress (
    session_id TEXT PRIMARY KEY NOT NULL,
    probe TEXT NOT NULL UNIQUE,
    address TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    measured_at TEXT NOT NULL DEFAULT ''
) STRICT
-- +billet:end

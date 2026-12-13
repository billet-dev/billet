-- migration 148: schedule_credentials
--
-- A SCHEDULE IS PAUSED WHEN THE CREDENTIAL THAT MADE IT OR LAST CHANGED IT IS REVOKED (#1421). A
-- schedule is a standing request that outlives the session or token that made it, so a revoked
-- (stolen or prompt-injected) token would otherwise leave a recurring unattended agent behind it.
--
-- made_by_credential and changed_by_credential name the credential of the grant that made a
-- schedule and of the one that last changed it, beside migration 136's client: session:<id> for an
-- edge session, token:<id> for a billet-minted token, by the ledger row's id, never a secret. They
-- are written from the grant the API is handed, as 136's are. Empty is a grant billet keeps no row
-- of (an issuer's bearer token; a proxy's sign-in is a session), or a row written before this
-- migration: nothing billet can revoke, so nothing pauses it on a revocation.
--
-- paused_by_revocation is the credential whose revocation paused the schedule, and
-- paused_by_revocation_at when, written in the revocation's own transaction (beside paused_at, which
-- a schedule paused already keeps), and both cleared when its owner resumes it. A resume takes their
-- own hand through a session or token made after that time: a credential the revoked one approved
-- before it (a device grant a stolen session minted) is never a fresh act. Empty is a schedule not
-- paused by a revocation.
--
-- Nothing is written to a row here, and no row is backfilled. A revocation finds the schedules it
-- pauses by these columns without an index: a deployment's schedules are few, bounded per owner.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN made_by_credential TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN changed_by_credential TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN paused_by_revocation TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN paused_by_revocation_at TEXT NOT NULL DEFAULT ''
-- +billet:end

-- migration 136: schedule_attribution
--
-- WHICH GRANT MADE A SCHEDULE, WHICH LAST CHANGED IT, AND WHICH DECIDED A TASK REQUEST
-- (#1656). A consent rule judged on what a schedule's maker was (#1623's own hand) can be judged
-- backwards only over rows that say who made them, and before this migration none did.
--
-- made_by_client and changed_by_client are the client of the grant that made a schedule and the
-- one that last changed it: a billet-minted token's client id (billet-cli for billet's own
-- command line), session for a browser session, issuer for an issuer's bearer token. An
-- application's key acts on no schedule. made_own_hand and changed_own_hand say whether that grant
-- was its person's own hand (webauth.Grant.OwnHand) when it acted. They are written from the
-- grant the API is handed, never from a request's body: the create's insert writes both pairs,
-- and every edit's transaction (a change, a pause or resume, a deletion) the changed pair; an
-- edit that changes nothing writes nothing. A firing, a run and anything the plane writes
-- changes neither.
--
-- decided_by_client and decided_own_hand are the same of the grant that last decided a task
-- request (a confirm or a discard), written with decided_by in the decision's own transaction;
-- a settlement of a delivery carries the confirming grant's.
--
-- An empty client is a row written before this migration, or a decision not yet made: billet has
-- no record of it, which is could-not-tell, never a grant that was not its owner's own hand. Its
-- own_hand reads 0 and means nothing beside it. No row is backfilled.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN made_by_client TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN made_own_hand INTEGER NOT NULL DEFAULT 0 CHECK (made_own_hand IN (0,1))
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN changed_by_client TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN changed_own_hand INTEGER NOT NULL DEFAULT 0 CHECK (changed_own_hand IN (0,1))
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_task_requests ADD COLUMN decided_by_client TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE workspace_task_requests ADD COLUMN decided_own_hand INTEGER NOT NULL DEFAULT 0 CHECK (decided_own_hand IN (0,1))
-- +billet:end

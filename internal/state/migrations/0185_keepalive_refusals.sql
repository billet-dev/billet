-- migration 185: keepalive_refusals
--
-- WHEN A DUE KEEP-ALIVE SLOT WAS FIRST REFUSED (#2535). On a deployment whose host stops when idle, contexts
-- due on one wake run in turn, and a slot nothing has room for waits in its place for an hour before it is
-- tried again after a back-off, since a due slot is what keeps the host up. Nothing recorded that a slot had
-- been refused already, so a control plane restarted within the hour gave it another, and so did the same
-- keep-alive set again, which forgets its attempts.
--
-- refused_at is when room or a quota first refused the slot refused_slot, and is read only while the
-- schedule's next_at is that slot; the retry of a slot skipped for want of room carries it on, so the hour is
-- counted once. Both empty is never refused, as is every row written before this.
--
-- held_room IS WHEN THE DEPLOYMENT'S CAP HAS ROOM AGAIN FOR THE SLOTS A STOP LEFT WAITING ON IT. A host may
-- stop with slots due that the cap starts nothing for, and is woken for the moment it does. slots_through
-- accounts for them, since they were a running control plane's when the stop began, so a wake that failed or
-- came long after would hide them: a start past held_room counts those still waiting, or fired that late.
-- Empty is no such slot, and a control plane that runs empties it.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE browser_keepalive_schedules ADD COLUMN refused_slot TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE browser_keepalive_schedules ADD COLUMN refused_at TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE idle_missed_reads ADD COLUMN held_room TEXT NOT NULL DEFAULT ''
-- +billet:end

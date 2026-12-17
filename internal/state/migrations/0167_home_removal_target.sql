-- migration 167: home_removal_target
--
-- AN EFS HOME'S REMOVAL ACTS ON THE ONE ACCESS POINT IT WAS ADMITTED FOR (#1465). The controller
-- carries an EFS removal out over several passes: a node empties the home through the owner's own
-- access point, and the access point is then deleted and proved gone by id. A removal that found
-- the owner's access point again at each pass, or made one, would act on whatever the owner holds
-- then: a ledger restored from before a removal finished would carry the removal on against a home
-- the owner was given after it, and empty it. So the access point is bound to the removal in the
-- transaction that admits it (`target`, an access point's id, '' for a CephFS removal), and the
-- controller acts on that id alone, never one it finds or makes: one gone before the removal emptied
-- it leaves the removal open for an operator, and an access point is never reused.
--
-- `phase` is how far an open removal has gone, moved forward only, each move a compare of the
-- phase it moves from: 'admitted', then 'emptied' once a node read the home's root back holding
-- nothing, then 'deleting' once its access point's delete is claimed, after which only the delete
-- and its proof remain, and a delete already proved is never mistaken for an access point removed
-- outside billet. Only an 'admitted' removal may be abandoned.
--
-- `attempted_until` is when the last step of the removal may still be running, on the control
-- plane's clock: a dispatch to a node, a delete of its access point, or its operator's tag of the
-- access point with its authority. An operator's abandonment, which lets the owner's starts go on,
-- is refused before it, so no node is emptying a home a start has just been given. Removals are
-- carried out least recently attempted first. '' is never attempted.
--
-- `revoking` is an abandonment's reservation, 1 once its operator began it: from then on no step of
-- the removal is claimed, no dispatch, no delete and no tag, so its fence runs out and the tag that
-- carries its authority (billet:removal on its access point) can be taken off with nothing writing it
-- again. A removal is abandoned only once reserved. It is never reset: a reserved removal is
-- abandoned or finishes.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE home_removals ADD COLUMN target TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE home_removals ADD COLUMN phase TEXT NOT NULL DEFAULT 'admitted'
-- +billet:end

-- +billet:statement
ALTER TABLE home_removals ADD COLUMN attempted_until TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE home_removals ADD COLUMN revoking INTEGER NOT NULL DEFAULT 0 CHECK (revoking IN (0, 1))
-- +billet:end

-- migration 167: home_removal_target
--
-- AN EFS HOME'S REMOVAL ACTS ON THE ONE ACCESS POINT IT WAS ADMITTED FOR (#1465). Its operator's
-- command carries an EFS removal out itself, over steps: a node empties the home through the owner's
-- own access point, and the access point is then deleted and proved gone by id. Nothing else carries
-- one out, so a removal a ledger restore put back does nothing until an operator runs the command
-- again. A removal that found the owner's access point again at each run, or made one, would act on
-- whatever the owner holds then, so the access point is bound to the removal in the transaction that
-- admits it (`target`, an access point's id, '' for a CephFS removal), and every run acts on that id
-- alone, never one it finds or makes: one gone before the removal emptied it leaves the removal open
-- for an operator, and an access point is never reused.
--
-- `phase` is how far an open removal has gone, each move a compare of the phase it moves from:
-- 'admitted', then 'emptied' once a node read the home's root back holding nothing, then 'deleting'
-- once its access point's delete is claimed, after which only the delete and its proof remain.
--
-- `attempted_until` is when the last step of a run may still be running, on the control plane's
-- clock: a node's emptying, a delete of its access point, or a tag of it. A run is claimed only once
-- it has passed, so two runs never overlap, and an operator's abandonment, which lets the owner's
-- starts go on, is refused before it, so no node is emptying a home a start has just been given. ''
-- is never attempted. `run` is the run that holds it, a random value of the run's own: every step of
-- a run, and every word it records, is a compare of its own run and a window not yet passed, so a run
-- that lost its claim, paused past its window or overtaken by another, writes and sends nothing more.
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
ALTER TABLE home_removals ADD COLUMN run TEXT NOT NULL DEFAULT ''
-- +billet:end

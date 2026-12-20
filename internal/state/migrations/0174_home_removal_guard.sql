-- migration 174: home_removal_guard
--
-- A CEPHFS HOME'S REMOVAL IS HELD TO THE HOME AS IT WAS ADMITTED (#2244). Its incarnation (`target`,
-- migration 167) says which subvolume it was, and a subvolume made again under the name is another; but
-- an incarnation alone does not say whether the home was given again since (a ledger restored from before
-- a later start admits a removal of a home its owner has used since), and a check read before `rm` cannot
-- stop a run that asks after the home was removed and made again. So a home's subvolume holds a guard, a
-- snapshot taken while it was empty by the start that made it, and a generation in its metadata that
-- every giving of a key moves; the removal records both as it read them when it was admitted.
--
-- `generation` is the home's generation then, 16 lower-case hex digits, or '' for a home that held none
-- (made before generations, or by an identity without the caps) and for every EFS removal. A run removes
-- nothing while the home's generation is another. `guarded` is 1 where the home held its guard then:
-- the run deletes that guard, the one named for the admitted incarnation, just before `rm`, so a run that
-- asks after the home was made again deletes nothing of the new home's and its `rm` is refused by the
-- new home's own guard. A run that finds the guard gone where no run of the removal could have deleted
-- it removes nothing. A removal admitted before this migration is a home without either, as its home was.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE home_removals ADD COLUMN generation TEXT NOT NULL DEFAULT ''
-- +billet:end

-- +billet:statement
ALTER TABLE home_removals ADD COLUMN guarded INTEGER NOT NULL DEFAULT 0 CHECK (guarded IN (0, 1))
-- +billet:end

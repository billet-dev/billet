-- migration 173: idle_stop
--
-- A BROWSER DEPLOYMENT'S IDLE STOP, ONE AT A TIME, RECORDED BEFORE IT TOUCHES ANYTHING (#2256).
-- The controller of a single-host browser deployment stops its own host once its deployment is
-- proved idle, and leaves behind a wake it wrote: an EventBridge Scheduler schedule that starts
-- the host again. Before it cordons its node, writes that schedule or asks EC2 to stop, it records
-- here what it is about to do, in the transaction that takes its cordon, so the controller that
-- starts next (on the same host, after the wake) undoes exactly what this stop did and nothing
-- else: the cordon taken at cordoned_at under the idle stop's actor, never an operator's taken
-- before or after it, and the schedule named schedule in schedule_group (Scheduler's default group
-- when empty), never another, whatever the configuration says by then.
--
-- phase says how far the stop went: cordoned (the node is cordoned and nothing outside the ledger
-- was asked), wake_written (the schedule was written and read back), stop_asked (EC2 was asked to
-- stop the instance). A start on another boot than boot_id is a host that stopped and was started
-- again, which undoes the stop whatever its phase; a start on the same boot with the stop asked is
-- a controller restarted in the seconds before its host shut down, which keeps the schedule, so a
-- stop that lands after it still wakes.
--
-- One row, so two stops cannot be under way at once; controller_epoch is the claim the stop was
-- begun under, and the row is the converge guard's to read (#2329), which refuses to begin while
-- one is recorded.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
CREATE TABLE idle_stop (
	id               INTEGER PRIMARY KEY CHECK (id = 1),
	phase            TEXT NOT NULL CHECK (phase IN ('cordoned', 'wake_written', 'stop_asked')),
	node             TEXT NOT NULL CHECK (node <> ''),
	cordoned_at      TEXT NOT NULL CHECK (cordoned_at <> ''),
	schedule         TEXT NOT NULL CHECK (schedule <> ''),
	schedule_group   TEXT NOT NULL,
	wake_at          TEXT NOT NULL CHECK (wake_at <> ''),
	instance         TEXT NOT NULL CHECK (instance <> ''),
	boot_id          TEXT NOT NULL CHECK (boot_id <> ''),
	controller_epoch INTEGER NOT NULL CHECK (controller_epoch > 0),
	began_at         TEXT NOT NULL CHECK (began_at <> '')
) STRICT
-- +billet:end

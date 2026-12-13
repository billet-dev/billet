-- migration 151: schedule_max_suspended
--
-- A SCHEDULE'S RUNS HOLD AT MOST ITS CAP OF SUSPENDED WORKSPACES (#1429). A run billet ends before
-- its agent finished (its time limit, or its agent never starting) suspends a workspace its policy
-- keeps, which stays suspended for its owner, counted against their workspace cap, even under
-- keep:<N>h, since a guarded removal reads a running guest's checkout and resuming one would start
-- its agent again unattended. A nightly schedule that keeps timing out would pile them up.
--
-- max_suspended is how many of its runs' workspaces may be suspended at once before the schedule
-- fires nothing more: a run past it is refused suspended_held, admitted nowhere, until its owner
-- resumes or removes one. Its owner sets it, within their workspace cap; every schedule, those
-- made before this migration among them, holds two until they do.
--
-- Everything between the markers below is PUBLISHED BYTES; the prose is not.
-- Reformat one tab and every ledger that applied this migration refuses to open.

-- +billet:statement
ALTER TABLE workspace_schedules ADD COLUMN max_suspended INTEGER NOT NULL DEFAULT 2 CHECK (max_suspended >= 1)
-- +billet:end

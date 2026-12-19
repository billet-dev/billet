-- migration 173: idle_stop
--
-- The twin of internal/state/migrations/0173_idle_stop.sql; the reasoning is there.

-- +billet:statement
CREATE TABLE idle_stop (
	id               bigint PRIMARY KEY CHECK (id = 1),
	phase            text NOT NULL CHECK (phase IN ('cordoned', 'wake_written', 'stop_asked')),
	node             text NOT NULL CHECK (node <> ''),
	cordoned_at      text NOT NULL CHECK (cordoned_at <> ''),
	schedule         text NOT NULL CHECK (schedule <> ''),
	schedule_group   text NOT NULL,
	wake_at          text NOT NULL CHECK (wake_at <> ''),
	instance         text NOT NULL CHECK (instance <> ''),
	boot_id          text NOT NULL CHECK (boot_id <> ''),
	controller_epoch bigint NOT NULL CHECK (controller_epoch > 0),
	began_at         text NOT NULL CHECK (began_at <> '')
);
-- +billet:end

package alloc

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/schedule"
)

// A SCHEDULE THAT WOULD FAIL EVERY FIRING IS PAUSED, AND STARVES NO OTHER (#1424): the due list is of
// ids alone, so a row that no longer parses is listed, never failing the list; its firing pauses it
// by its id. One whose timezone gives no next slot has that slot refused, said in a run of its own,
// and is paused; and a schedule beside them fires as ever.
func TestAScheduleThatWouldFailEveryFiringIsPaused(t *testing.T) {
	t.Parallel()

	a, clock, g, broken := scheduled(t)
	f := homed(t, a, g)
	ctx := t.Context()

	zoned, err := a.CreateSchedule(ctx, scheduleRequest("zoned"), quotas())
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	fine, err := a.CreateSchedule(ctx, scheduleRequest("fine"), quotas())
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	for id, set := range map[string]string{broken.ID: "anchor = 'not-a-time'", zoned.ID: "timezone = 'Nowhere/Nothing'"} {
		if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE workspace_schedules SET `+set+` WHERE id = $1`, id)

			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	clock.set(time.Date(2026, 12, 3, 9, 1, 0, 0, time.UTC))

	// LISTED, ALL THREE, and read past one at a time by the cursor.
	all, err := a.DueSchedules(ctx, clock.now(), DueSchedule{}, 10)
	if err != nil || len(all) != 3 {
		t.Fatalf("DueSchedules = %v (%v), want three, the unreadable row among them", all, err)
	}

	var after DueSchedule

	for i := range all {
		page, err := a.DueSchedules(ctx, clock.now(), after, 1)
		if err != nil || len(page) != 1 || page[0].ID != all[i].ID {
			t.Fatalf("page %d = %v (%v), want %s", i, page, err, all[i].ID)
		}

		after = page[0]
	}

	if rest, err := a.DueSchedules(ctx, clock.now(), after, 1); err != nil || len(rest) != 0 {
		t.Fatalf("past the last due schedule the list is %v (%v), want empty", rest, err)
	}

	// THE UNREADABLE ROW: paused by its id, its firing answered unreadable.
	if _, fired, err := a.FireSlot(ctx, broken.ID, f); !errors.Is(err, ErrScheduleUnreadable) || fired {
		t.Fatalf("firing a schedule whose row does not parse answered %t, %v, want ErrScheduleUnreadable", fired, err)
	}

	var paused string
	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT paused_at FROM workspace_schedules WHERE id = $1`, broken.ID).
			Scan(&paused)
	}); err != nil || paused == "" {
		t.Fatalf("the unreadable schedule's pause is %q (%v), want it paused", paused, err)
	}

	// THE ZONE THAT GIVES NO SLOT: its slot refused, saying why, and the schedule paused.
	run, fired, err := a.FireSlot(ctx, zoned.ID, f)
	if err != nil || !fired || run.Outcome != schedule.OutcomeRefused || run.Reason != schedule.ReasonScheduleUnreadable {
		t.Fatalf("firing a schedule whose timezone gives no slot answered %+v, %t, %v; want its slot refused as "+
			"unreadable", run, fired, err)
	}

	if got, err := a.Schedule(ctx, zoned.ID); err != nil || !got.Paused() {
		t.Fatalf("the schedule whose timezone gives no slot is %+v (%v), want it paused", got, err)
	}

	// THE ONE BESIDE THEM fires as ever.
	if run, fired, err := a.FireSlot(ctx, fine.ID, f); err != nil || !fired || run.State != schedule.RunFiring {
		t.Fatalf("firing the schedule beside them answered %+v, %t, %v; want it firing", run, fired, err)
	}

	// NOTHING DUE NOW: the two paused, the third moved to its next slot.
	if due, err := a.DueSchedules(ctx, clock.now(), DueSchedule{}, 10); err != nil || len(due) != 0 {
		t.Fatalf("after the pass the due list is %v (%v), want empty", due, err)
	}

	// A SECOND FIRING records nothing more.
	if _, fired, err := a.FireSlot(ctx, zoned.ID, f); err != nil || fired {
		t.Fatalf("firing a paused schedule again answered %t, %v, want nothing", fired, err)
	}

	if runs := runsOf(t, a, zoned); len(runs) != 1 || runs[0].Outcome != schedule.OutcomeRefused ||
		runs[0].Reason != schedule.ReasonScheduleUnreadable {
		t.Fatalf("the paused schedule has runs %+v, want its one slot recorded refused as unreadable", runs)
	}
}

// A MISSED STRETCH ASKS ITS NEXT SLOT TOO (#1424): a schedule whose zone gives none, reached past its
// grace, has that slot refused and is paused, never recorded missed and left due.
func TestAMissedScheduleThatGivesNoSlotIsPaused(t *testing.T) {
	t.Parallel()

	a, clock, g, s := scheduled(t)
	f := homed(t, a, g)
	ctx := t.Context()

	if err := a.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workspace_schedules SET timezone = 'Nowhere/Nothing' WHERE id = $1`, s.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	clock.set(time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC))

	run, fired, err := a.FireSlot(ctx, s.ID, f)
	if err != nil || !fired || run.Outcome != schedule.OutcomeRefused || run.Reason != schedule.ReasonScheduleUnreadable {
		t.Fatalf("firing a missed slot whose zone gives no next one answered %+v, %t, %v; want it refused as "+
			"unreadable", run, fired, err)
	}

	if got, err := a.Schedule(ctx, s.ID); err != nil || !got.Paused() {
		t.Fatalf("the schedule is %+v (%v), want it paused", got, err)
	}
}

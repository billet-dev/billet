package alloc

import (
	"testing"
	"time"

	"github.com/junioryono/billet/internal/schedule"
)

// A RUN OF A SCHEDULE SAVED IN THE DEFAULT MODE BEFORE IS TOLD AUTO (#1321): its workspace's task
// records the mode the run starts in, so its agent is always told one and never waits for an
// approval nobody gives.
func TestARunOfAScheduleSavedInTheDefaultIsToldAuto(t *testing.T) {
	t.Parallel()

	a, clock, g, s := scheduled(t)
	f := homed(t, a, g)

	s, err := a.EditSchedule(t.Context(), s.ID, s.Epoch, func(s *schedule.Schedule) error {
		s.PermissionMode = schedule.PermissionDefault

		return nil
	})
	if err != nil {
		t.Fatalf("save the schedule in the default, as one saved before: %v", err)
	}

	clock.set(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))

	run, _, err := a.FireSlot(t.Context(), s.ID, f)
	if err != nil {
		t.Fatal(err)
	}

	fired, err := a.Schedule(t.Context(), s.ID)
	if err != nil {
		t.Fatal(err)
	}

	_, ws, err := a.StartRun(t.Context(), run.ID, run.Epoch, ScheduledStart{
		Owner: ProvedOwner{User: 583231, Organisation: 9919, Repository: 7777}, GoldenID: g.ID,
		CreatedBy: "schedule:" + s.ID, ScheduleEpoch: fired.Epoch, Deadline: run.Slot.Add(15 * time.Minute),
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	if _, mode, found, err := a.WorkspaceTask(t.Context(), ws.ID); err != nil || !found ||
		mode != schedule.PermissionAuto {
		t.Errorf("the run of a schedule saved in the default is told %q (%t, %v), want auto", mode, found, err)
	}
}

package alloc

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/schedule"
)

// A SCHEDULE ASKED PAUSED IS RECORDED PAUSED, IN THE TRANSACTION THAT RECORDS IT, AND FIRES NOTHING
// (#1321): what a schedule in auto that MCP makes is, awaiting its owner's confirmation, so not one
// slot fires before its owner resumes it. A schedule not asked paused fires its slot.
func TestAScheduleAskedPausedFiresNothing(t *testing.T) {
	t.Parallel()

	a, clock, g, _ := scheduled(t)
	f := homed(t, a, g)

	asked := scheduleRequest("unconfirmed")
	asked.PermissionMode, asked.Paused = schedule.PermissionAuto, true

	paused, err := a.CreateSchedule(t.Context(), asked, quotas())
	if err != nil {
		t.Fatalf("CreateSchedule paused: %v", err)
	}

	if got, err := a.Schedule(t.Context(), paused.ID); err != nil || !got.Paused() {
		t.Fatalf("a schedule asked paused reads %+v (%v), want paused", got, err)
	}

	confirmed, err := a.CreateSchedule(t.Context(), scheduleRequest("confirmed"), quotas())
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	// ITS FIRST SLOT, AND PAST IT.
	clock.set(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))

	if run, fired, err := a.FireSlot(t.Context(), paused.ID, f); err != nil || fired || run.ID != "" {
		t.Errorf("a paused schedule's slot fired %+v (%t, %v), want nothing", run, fired, err)
	}

	if _, fired, err := a.FireSlot(t.Context(), confirmed.ID, f); err != nil || !fired {
		t.Errorf("a schedule not asked paused did not fire its slot: %t, %v", fired, err)
	}
}

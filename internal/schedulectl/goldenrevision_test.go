package schedulectl

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/schedule"
)

// A RUN WHOSE GOLDEN IS RECORDED TOO OLD FOR A SCHEDULED RUN ENDS golden_too_old BEFORE ANYTHING IS
// STARTED (#1321, #1427): every fork of it would be refused while held, so no workspace is made and no
// compute placed, and the day's run its quotas counted is given back. A golden recorded at the
// revision, or whose revision is not recorded, starts, its fork judged at its restore.
func TestARunOnAGoldenRecordedTooOldStartsNothing(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		revision int
		refused  bool
	}{
		"recorded below":   {revision: guesthold.ScheduledRevision - 1, refused: true},
		"recorded at it":   {revision: guesthold.ScheduledRevision},
		"not recorded":     {revision: 0},
		"recorded far off": {revision: guesthold.TaskRevision, refused: true},
	} {
		h := newHarness(t, schedule.EndDestroy, 0)
		ctx := t.Context()

		goldens, err := h.a.PublishedGoldens(ctx)
		if err != nil || len(goldens) != 1 {
			t.Fatalf("%s: the harness's goldens: %v (%v)", name, goldens, err)
		}

		if recorded, err := h.a.RecordGoldenRevision(ctx, goldens[0].ID, c.revision); err != nil ||
			recorded != (c.revision > 0) {
			t.Fatalf("%s: recorded %t (%v)", name, recorded, err)
		}

		h.clock.set(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))
		h.pass(t)

		run := h.only(t)

		switch {
		case c.refused && (run.State != schedule.RunEnded || run.Outcome != schedule.OutcomeFailed ||
			run.Reason != schedule.ReasonGoldenTooOld || run.WorkspaceID != "" || run.ComputeID != "" || run.Admitted):
			t.Errorf("%s: the run is %s/%s/%s on %q (%q) admitted %t, want ended failed golden_too_old with nothing "+
				"started and its day's run given back", name, run.State, run.Outcome, run.Reason, run.WorkspaceID,
				run.ComputeID, run.Admitted)
		case !c.refused && (run.State != schedule.RunStarting || run.WorkspaceID == ""):
			t.Errorf("%s: the run is %s/%s/%s, want starting on a workspace", name, run.State, run.Outcome,
				run.Reason)
		}
	}
}

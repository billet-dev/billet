package guesthold

import "testing"

// A SCHEDULED RUN RUNS AS THIS BILLET RUNS ONE FROM REVISION 13 (#1321): a golden captured by a
// billet before then names no auto mode nor skips bypassPermissions' one-time dialog, so every
// scheduled run is refused on it before anything of its task runs; this billet's guest runs it.
func TestAGuestRunsAScheduledRunFromTheRevisionThatDoes(t *testing.T) {
	t.Parallel()

	if BarrierRevision < ScheduledRevision {
		t.Fatalf("this billet's barrier is revision %d, below the scheduled runs' %d, which its start runs",
			BarrierRevision, ScheduledRevision)
	}

	for revision, runs := range map[int]bool{TaskRevision: false, UnattendedRevision: false, PublishRevision: false,
		13: true, 14: true} {
		if RunsScheduled(revision) != runs {
			t.Errorf("a guest of revision %d runs a scheduled run: %t, want %t", revision, RunsScheduled(revision), runs)
		}
	}
}

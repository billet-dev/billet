package schedulectl

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/schedule"
)

// A RUN WHOSE WORKSPACE A STORAGE LIMIT REFUSES IS REFUSED FOR IT (#516), said as storage_cap and
// never as a workspace that failed: the harness's own workspace, its owner's, reserves the 32 GiB
// its node creates a checkout at and its golden's 8 GiB disk, and the run's would take as much again,
// past its owner's 72 GiB, which the two checkouts alone would fit.
func TestARunTheStorageLimitRefusesIsRefusedForIt(t *testing.T) {
	t.Parallel()

	h := newHarnessSealed(t, schedule.EndDestroy, 0, true, alloc.WithStorageLimits(alloc.StorageLimits{
		PerOwner: 72 << 30,
	}))

	h.clock.set(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC))
	h.pass(t)

	run := h.only(t)
	if run.State != schedule.RunEnded || run.Outcome != schedule.OutcomeRefused || run.Reason != schedule.ReasonStorageCap ||
		run.WorkspaceID != "" || run.Admitted {
		t.Fatalf("a run its storage limit refuses is %+v, want ended refused for storage_cap with no workspace", run)
	}
}

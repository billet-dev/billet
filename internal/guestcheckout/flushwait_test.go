package guestcheckout

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A SUSPEND WAITS FOR BILLET'S OWN FLUSH OF THE HOME BEFORE IT ASKS WHAT HOLDS IT (#1158), and
// the wait comes out of the sync's bound, so a suspend takes no longer than SuspendBound says.
func TestASuspendWaitsForTheHomesFlushOutOfItsSyncsBound(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		took time.Duration
		want State
	}{
		{0, Suspended}, {3 * time.Second, Suspended},
		// ONE THAT ANSWERS ONLY AS THE BOUND ENDS leaves the sync nothing, and is refused
		// before a holder is ended.
		{SyncBound, Unsettled},
	} {
		synctest.Test(t, func(t *testing.T) {
			g := newBarrierGuest(t)
			g.home.flushed = func(context.Context) error {
				time.Sleep(tc.took)

				return nil
			}

			left := time.Duration(-1)

			g.agent.onSync = func(ctx context.Context) {
				if by, ok := ctx.Deadline(); ok {
					left = time.Until(by)
				}
			}

			got := g.ask(suspendReq(attemptA, true))
			if got.State != tc.want || g.home.waited != 1 {
				t.Fatalf("a suspend during a flush of %s = %+v, waited for %d times; want %s", tc.took, got,
					g.home.waited, tc.want)
			}

			if tc.want == Suspended {
				if left != SyncBound-tc.took {
					t.Errorf("the sync was given %s after a flush of %s, want %s", left, tc.took, SyncBound-tc.took)
				}

				return
			}

			if acts := g.agent.acts(); got.Why != WhySync || strings.Contains(acts, "holders") {
				t.Errorf("a suspend whose bound the flush took = %+v and did %s", got, acts)
			}
		})
	}
}

// A FLUSH THAT DOES NOT RETURN REFUSES THE SUSPEND AS A SYNC THAT DOES NOT, within the sync's
// bound and before anything of the home is ended or unmounted, and the guest is let go.
func TestAFlushThatDoesNotReturnRefusesASuspend(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.home.flushed = func(ctx context.Context) error {
		if by, ok := ctx.Deadline(); !ok || time.Until(by) > SyncBound {
			t.Errorf("the flush is waited for until %s (%t), want within %s", by, ok, SyncBound)
		}

		return context.DeadlineExceeded
	}

	if got := g.ask(suspendReq(attemptA, true)); got.State != Unsettled || got.Why != WhySync {
		t.Fatalf("a suspend whose home's flush hung = %+v, want refused for its sync", got)
	}

	if acts := g.agent.acts(); strings.Contains(acts, "holders") || strings.Contains(acts, "unmount") ||
		!strings.Contains(acts, "start") {
		t.Errorf("a suspend whose home's flush hung did %s", acts)
	}

	if j := g.journal.get(t); j.Phase != PhaseIdle || len(g.apps.frozen) != 0 {
		t.Errorf("a refused suspend left the journal %s and %d cgroups frozen", j.Phase, len(g.apps.frozen))
	}
}

// A SUSPEND THAT FOUND NO HOME WAITS FOR NO FLUSH OF ONE.
func TestASuspendWithNoHomeWaitsForNoFlush(t *testing.T) {
	t.Parallel()

	g := newBarrierGuest(t)
	g.home.mounted = false

	if got := g.ask(suspendReq(attemptA, false)); got.State != Suspended || g.home.waited != 0 {
		t.Errorf("a suspend with no home = %+v, its flush waited for %d times", got, g.home.waited)
	}
}

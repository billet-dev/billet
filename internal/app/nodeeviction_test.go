package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/store/ceph"
)

// THE SWEEP RUNS BETWEEN FULL PASSES, every supersededSweepEvery, and the full pass
// at once and every cacheEvictionEvery, one at a time and through the tickers the
// node really runs on.
func TestTheNodeSweepsSupersededGenerationsBetweenFullPasses(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())

		var passes, sweeps, running int

		overlapped := false
		track := func(count *int) func() {
			return func() {
				running++
				if running > 1 {
					overlapped = true
				}
				*count++
				running--
			}
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			runEviction(ctx, track(&passes), track(&sweeps))
		}()

		time.Sleep(cacheEvictionEvery + time.Minute)
		synctest.Wait()

		cancel()
		<-done

		if want := int(cacheEvictionEvery / supersededSweepEvery); sweeps != want {
			t.Errorf("the node swept %d times in %s, want %d", sweeps, cacheEvictionEvery, want)
		}
		if passes != 2 {
			t.Errorf("the node ran %d full passes in %s, want one at once and one at its end", passes,
				cacheEvictionEvery)
		}
		if overlapped {
			t.Error("a sweep and a pass ran at the same time")
		}
	})
}

// THE CEPH STORE IS ONE, so the node's assertion finds the sweep on the store it
// really runs; a store that lost the method would otherwise be swept never.
var _ supersededEvictor = (*ceph.Client)(nil)

// AND IT EVICTS UNDER PRESSURE, for the same reason.
var _ pressureEvictor = (*ceph.Client)(nil)

// THE STORE HOLDS REPOSITORIES TO THEIR QUOTAS (#1720), as the eviction pass asks of it.
var _ refQuotaHolder = (*ceph.Client)(nil)

// A PASS AND A SWEEP NEVER OVERLAP, AND A STOP ENDS THE LOOP AT AN IN-FLIGHT SWEEP:
// a sweep due while the first pass runs waits for it, and once the context ends
// the loop returns as soon as the sweep in hand does, starting nothing more.
func TestTheEvictionLoopSerialisesAndStopsAtAnInFlightSweep(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())

		releasePass := make(chan struct{})
		sweepEntered := make(chan struct{})

		var passes, sweeps int

		evict := func() {
			passes++
			if passes == 1 {
				<-releasePass
			}
		}
		sweep := func() {
			sweeps++
			if sweeps == 1 {
				close(sweepEntered)
				<-ctx.Done()
			}
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			runEviction(ctx, evict, sweep)
		}()

		// THE FIRST PASS HOLDS PAST TWO SWEEP TICKS, and no sweep enters.
		time.Sleep(2*supersededSweepEvery + time.Minute)
		synctest.Wait()

		if sweeps != 0 {
			t.Fatalf("%d sweep(s) ran while the first pass held", sweeps)
		}

		close(releasePass)
		<-sweepEntered

		// A STOP WHILE THE SWEEP IS IN HAND: the loop returns once it does.
		cancel()
		<-done

		if sweeps != 1 {
			t.Errorf("the loop ran %d sweep(s), want the one in hand and none after the stop", sweeps)
		}
		if passes != 1 {
			t.Errorf("the loop ran %d pass(es), want the first only", passes)
		}
	})
}

// A TICK THAT CAME DUE DURING A SWEEP STARTS NOTHING AFTER A STOP. It is ready
// beside the stop, and select picks between ready cases at random, so the case is
// staged many times: a loop that dispatched the tick unasked would start a second
// sweep in about half of them.
func TestATickPendingAtAStopStartsNoSweep(t *testing.T) {
	t.Parallel()

	for attempt := range 32 {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())

			release := make(chan struct{})
			entered := make(chan struct{})

			var passes, sweeps int

			sweep := func() {
				sweeps++
				if sweeps == 1 {
					close(entered)
					<-release
				}
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				runEviction(ctx, func() { passes++ }, sweep)
			}()

			<-entered

			// THE SWEEP SPANS ANOTHER TICK, then the stop comes, then the sweep ends.
			time.Sleep(supersededSweepEvery + time.Minute)
			synctest.Wait()
			cancel()
			close(release)
			<-done

			if sweeps != 1 || passes != 1 {
				t.Fatalf("attempt %d: after the stop the loop ran %d sweep(s) and %d pass(es), want 1 and 1",
					attempt, sweeps, passes)
			}
		})
	}
}

// sweeperStore is a store with the superseded sweep, which answers err and
// records the context it was given.
type sweeperStore struct {
	sweeps int
	err    error
	ctx    context.Context
}

func (s *sweeperStore) Evict(context.Context, time.Duration) error { return nil }

func (s *sweeperStore) EvictSuperseded(ctx context.Context) error {
	s.sweeps++
	s.ctx = ctx

	return s.err
}

// passOnlyStore is a store without one.
type passOnlyStore struct{}

func (passOnlyStore) Evict(context.Context, time.Duration) error { return nil }

// THE SWEEP ASKS A STORE THAT HAS ONE, AND SAYS WHEN IT FAILED; a store without
// one is asked nothing.
func TestTheSweepAsksOnlyAStoreThatHasOne(t *testing.T) {
	t.Parallel()

	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, nil))

	store := &sweeperStore{err: errors.New("ceph: the cache lock was held 31s")}

	given, stop := context.WithCancel(t.Context())
	defer stop()

	sweepSuperseded(given, store, log)

	if store.sweeps != 1 {
		t.Errorf("the store was swept %d times, want once", store.sweeps)
	}

	stop()

	if store.ctx == nil || store.ctx.Err() == nil {
		t.Error("cancelling the sweep's context did not reach the store's, so a stop would not reach it")
	}
	if !strings.Contains(logged.String(), "could not sweep superseded cache generations") ||
		!strings.Contains(logged.String(), "held 31s") {
		t.Errorf("the failure was logged as %q, want it said with its cause", logged.String())
	}

	logged.Reset()
	sweepSuperseded(t.Context(), passOnlyStore{}, log)

	if logged.Len() != 0 {
		t.Errorf("a store without the sweep logged %q", logged.String())
	}
}

// pressureStore is a store with both sweeps, recording their order.
type pressureStore struct {
	order  []string
	report ceph.PressureReport
	err    error
	// evicts is what each pass takes, the last answering for every one after it, in place of
	// the report's own; took is how long a pass lasts.
	evicts []int
	took   time.Duration
	passes int
	// defers is how many passes, the first ones, find earlier removals not deleted yet.
	defers int
	// unread is how many of those, the last ones, could not tell instead.
	unread int
	// unreadFirst is how many of those, the first ones, could not tell instead.
	unreadFirst int
	// cuts is how many passes, the first ones, their budget ended on ones they could not take.
	cuts int
}

func (s *pressureStore) Evict(context.Context, time.Duration) error { return nil }

func (s *pressureStore) EvictSuperseded(context.Context) error {
	s.order = append(s.order, "superseded")

	return nil
}

func (s *pressureStore) EvictUnderPressure(context.Context) (ceph.PressureReport, error) {
	s.order = append(s.order, "pressure")
	time.Sleep(s.took)

	report := s.report
	switch {
	case s.passes < s.defers:
		report.Deferred = fmt.Errorf("9 %w", ceph.ErrNotDeletedYet)
		if s.passes >= s.defers-s.unread || s.passes < s.unreadFirst {
			report.Deferred = errors.New("the trash could not be listed")
		}
	case len(s.evicts) > 0:
		report.Evicted = s.evicts[min(s.passes-s.defers, len(s.evicts)-1)]
	}
	report.CutShort = report.CutShort || s.passes < s.cuts
	s.passes++
	if s.cuts > 0 && !report.CutShort {
		return report, nil
	}

	return report, s.err
}

// EVERY SWEEP ASKS ABOUT PRESSURE, AFTER THE SUPERSEDED GENERATIONS GO, and says
// what it found: a pool past its threshold with the fill and what was evicted, a
// failure with its cause, and nothing for a pool with room.
func TestTheSweepEvictsUnderPressureAfterTheSupersededGo(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		report ceph.PressureReport
		err    error
		evicts []int
		want   []string
		quiet  bool
	}{
		"room": {report: ceph.PressureReport{Read: true, Fill: 0.5, Target: 0.75, Ceiling: 0.87, CeilingRead: true,
			Threshold: 0.75}, quiet: true},
		"past nearfull already": {report: ceph.PressureReport{Read: true, Fill: 0.3, Target: 0.75, CeilingRead: true},
			want: []string{"past Ceph's nearfull already", "evicted at any fill", "past its fill threshold"}},
		// A CEILING CEPH'S NEARFULL PUTS BELOW THE TARGET BINDS, and one it could not tell
		// leaves the target alone; each is said (#1524).
		"a lower ceiling": {report: ceph.PressureReport{Fill: 0.5, Target: 0.75, Ceiling: 0.6, CeilingRead: true,
			Threshold: 0.6},
			want: []string{"below its configured target", "target=0.75", "ceiling=0.6"}},
		"no ceiling told": {report: ceph.PressureReport{Fill: 0.5, Target: 0.4, Threshold: 0.4,
			CeilingUnread: errors.New("two device classes")},
			want: []string{"configured target alone", "target=0.4", "two device classes"}},
		"pressed": {report: ceph.PressureReport{Read: true, Fill: 0.88, Threshold: 0.75}, evicts: []int{31, 0},
			want: []string{"past its fill threshold", "fill=0.88", "evicted=31"}},
		// PRESSED WITH NOTHING TO TAKE is said too: a pool past its threshold that
		// pressure cannot relieve is the operator's to look at.
		"pressed, nothing to take": {report: ceph.PressureReport{Read: true, Fill: 0.9, Threshold: 0.75}, want: []string{"past its fill threshold", "evicted=0", "no cache generation can be evicted"}},
		// A PURGE'S FAILURE IS THE TRASH'S, never an eviction's.
		"room, a purge that failed": {report: ceph.PressureReport{Read: true, Fill: 0.5, Threshold: 0.75,
			CeilingRead: true, Ceiling: 0.87, PurgeErr: errors.New("held open")},
			want: []string{"could not purge all", "held open"}},
		"unread": {err: errors.New("ceph: read how full the cache pool is: no monitors"), want: []string{"short of room", "no monitors"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var logged bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logged, nil))
			store := &pressureStore{report: tc.report, err: tc.err, evicts: tc.evicts}

			sweepSuperseded(t.Context(), store, log)

			if got := strings.Join(store.order, ","); !strings.HasPrefix(got, "superseded,pressure") ||
				len(store.order) != 1+max(1, len(tc.evicts)) {
				t.Errorf("the sweep ran %v, want the superseded sweep and then pressure", store.order)
			}
			if tc.quiet && logged.Len() != 0 {
				t.Errorf("a pool with room logged %q", logged.String())
			}
			// A FILL NOBODY READ IS NOT PRESSURE: the failure is said, the
			// threshold is not.
			if tc.err == nil && strings.Contains(logged.String(), "could not evict") {
				t.Errorf("a sweep that did not fail logged %q", logged.String())
			}
			if tc.err != nil && strings.Contains(logged.String(), "past its fill threshold") {
				t.Errorf("an unread fill was logged as pressure: %q", logged.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(logged.String(), want) {
					t.Errorf("the sweep logged %q, want it to say %q", logged.String(), want)
				}
			}
		})
	}
}

// PRESSURE GOES ON WHILE IT TAKES SOMETHING (#2591), one pass after another in the tick that
// began it, and gives way once the next superseded sweep is due however full the pool still is.
func TestPressureGoesOnWhileThePoolIsPastItsThreshold(t *testing.T) {
	t.Parallel()

	pressed := ceph.PressureReport{Read: true, Fill: 0.9, Threshold: 0.75, Target: 0.75}
	full := pressed
	full.NearlyFull = true
	for name, tc := range map[string]struct {
		store *pressureStore
		want  int
		says  string
		waits time.Duration
		// pending is how often it says that earlier removals keep it waiting, once where zero.
		pending int
	}{
		"until a pass takes nothing": {store: &pressureStore{report: pressed, evicts: []int{9, 9, 0}}, want: 3,
			says: "no cache generation can be evicted"},
		// A PASS THAT SPENT ITS TIME UNDER THE LOCK says so as an error, having taken some.
		"past a pass that ran out of time": {store: &pressureStore{report: pressed, evicts: []int{9, 9, 0},
			err: errors.New("the cache lock was held 2m0s")}, want: 3, says: "held 2m0s"},
		// ONE ITS BUDGET ENDED HAS NOT TRIED EVERYTHING, and the next begins after what it tried.
		"past a pass cut short that took nothing": {store: &pressureStore{report: ceph.PressureReport{Read: true,
			Fill: 0.9, Threshold: 0.75, CutShort: true}, evicts: []int{0}, took: supersededSweepEvery / 4}, want: 4,
			says: "at its last reading and the next sweep is due"},
		// ONE FULL ROUND THAT TOOK NOTHING ENDS IT, and the log says so once.
		"until a round found nothing to take": {store: &pressureStore{report: pressed, cuts: 3, evicts: []int{0},
			err: errors.New("the cache lock was held 2m0s")}, want: 4, says: "no cache generation can be evicted"},
		"until the next sweep is due": {store: &pressureStore{report: pressed, evicts: []int{9},
			took: supersededSweepEvery / 4}, want: 4, says: "at its last reading and the next sweep is due"},
		"not past a lock it may still hold": {store: &pressureStore{report: ceph.PressureReport{Read: true,
			Fill: 0.9, Threshold: 0.75, LockInDoubt: true}, evicts: []int{9},
			err: errors.New("the cache lock may still be held")}, want: 1, says: "may still be held"},
		// WHAT WAS REMOVED BEFORE AND IS NOT DELETED YET is waited for, a few times.
		"once what it took is deleted": {store: &pressureStore{report: pressed, defers: 1, evicts: []int{9, 0}},
			want: 3, says: "nothing more is evicted until it is", waits: pressureDeferralWait},
		"not while what it took stays undeleted": {store: &pressureStore{report: pressed, defers: 9}, want: 3,
			says: "9 already removed", waits: 2 * pressureDeferralWait},
		// NEARLY FULL, IT GOES ON ASKING, calmly and saying so once, until the next sweep is due.
		"while nearly full, until the next sweep is due": {store: &pressureStore{report: full, defers: 99},
			want: int(supersededSweepEvery / nearlyFullDeferralWait), waits: supersededSweepEvery,
			says: "at its last reading and the next sweep is due"},
		"while nearly full, once what it took is deleted": {store: &pressureStore{report: full, defers: 9,
			evicts: []int{9, 0}}, want: 11, waits: 9 * nearlyFullDeferralWait, says: "no cache generation can be evicted"},
		// ONE THAT CANNOT TELL IS SAID EACH TIME, after pending ones too.
		"while nearly full, though it cannot tell": {store: &pressureStore{report: full, defers: 4, unread: 3,
			evicts: []int{0}}, want: 5, waits: 4 * nearlyFullDeferralWait, says: "could not be listed", pending: 4},
		// AND PENDING ONES ARE SAID after one that could not tell, once.
		"while nearly full, pending after it could not tell": {store: &pressureStore{report: full, defers: 4,
			unreadFirst: 1, evicts: []int{0}}, want: 5, waits: 4 * nearlyFullDeferralWait, says: "9 already removed", pending: 2},
		// NO WAIT PAST THE TIME PASSES MAY BEGIN.
		"while nearly full, a wait cut to what is left": {store: &pressureStore{report: full, defers: 99,
			took: supersededSweepEvery - 2*time.Second}, want: 1, waits: 2 * time.Second,
			says: "at its last reading and the next sweep is due"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				var logged bytes.Buffer
				began := time.Now()
				if sweepSuperseded(t.Context(), tc.store, slog.New(slog.NewTextHandler(&logged, nil))) {
					t.Error("it says a pool still past its threshold has room")
				}

				if waited := time.Since(began) - time.Duration(tc.store.passes)*tc.store.took; waited != tc.waits {
					t.Errorf("it waited %s between passes, want %s", waited, tc.waits)
				}
				if tc.store.passes != tc.want {
					t.Errorf("pressure made %d passes, want %d", tc.store.passes, tc.want)
				}
				if !strings.Contains(logged.String(), tc.says) {
					t.Errorf("it logged %q, want it to say %q", logged.String(), tc.says)
				}
				if n := strings.Count(logged.String(), "no cache generation can be evicted"); n > 1 {
					t.Errorf("it said %d times that nothing can be evicted, want once", n)
				}
				if n := strings.Count(logged.String(), "nothing more is evicted until it is"); n != max(tc.pending, 1) && tc.store.report.NearlyFull {
					t.Errorf("it said %d times what it waits for, want %d", n, max(tc.pending, 1))
				}
				if tc.store.cuts > 0 && strings.Contains(logged.String(), "are evicted ahead") {
					t.Errorf("a round that took nothing says it evicts: %q", logged.String())
				}
				if n := strings.Count(logged.String(), "could not tell the fill"); n > 1 {
					t.Errorf("the ceiling was said %d times in one sweep, want once", n)
				}
			})
		})
	}

	// A STOP ENDS IT AFTER THE PASS IN HAND.
	ctx, cancel := context.WithCancel(t.Context())
	store := &pressureStore{report: pressed, evicts: []int{9}}
	sweepSuperseded(ctx, stopsAfter{store, 2, cancel}, slog.New(slog.DiscardHandler))
	if store.passes != 2 {
		t.Errorf("pressure made %d passes, want the two before the stop", store.passes)
	}
}

// stopsAfter cancels its sweep's context during the pass that makes n.
type stopsAfter struct {
	*pressureStore
	n    int
	stop context.CancelFunc
}

func (s stopsAfter) EvictUnderPressure(ctx context.Context) (ceph.PressureReport, error) {
	report, err := s.pressureStore.EvictUnderPressure(ctx)
	if s.passes == s.n {
		s.stop()
	}

	return report, err
}

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// backlogStore is a store whose marking stops after budget writes, as the Ceph store's does after
// its minute, and makes the marks under the scopes it is given exactly the plan's, a withdrawal
// costing a write too. It records every step a pass or a sweep takes of it.
type backlogStore struct {
	quotaHolder
	budget int
	marked map[string]bool
	steps  []string
	// pressure is what the pool's pressure sweeps answer, the last for every one after it; none
	// is a pool with room.
	pressure    []ceph.PressureReport
	pressureErr error
	// superseded is what the superseded sweep answers, and fails fails the marking.
	superseded, fails error
	// slow is how long the marking waits for the lock before it begins.
	slow time.Duration
}

var roomInPool = ceph.PressureReport{Read: true, Fill: 0.5, Target: 0.75, Threshold: 0.75, CeilingRead: true, Ceiling: 0.9}

func (s *backlogStore) SetQuotaMarks(ctx context.Context, scopes []string, take []ceph.QuotaMark) ([]string, error) {
	s.steps = append(s.steps, "mark")
	if s.fails != nil {
		return nil, s.fails
	}

	if s.slow > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.slow):
		}
	}

	wanted, leave := map[string]bool{}, map[string]bool{}
	for _, m := range take {
		if m.Leave {
			leave[m.Key] = true
		} else {
			wanted[m.Key] = true
		}
	}

	var stand []string

	wrote := 0
	for _, k := range s.report.Keys {
		if leave[k.Key] || !slices.ContainsFunc(scopes, func(scope string) bool { return strings.HasPrefix(k.Key, scope) }) {
			continue
		}

		if s.marked[k.Key] != wanted[k.Key] {
			if wrote == s.budget {
				return stand, errors.Join(ceph.ErrQuotaMarkBudget, nil)
			}

			s.marked[k.Key] = wanted[k.Key]
			wrote++
		}

		if wanted[k.Key] {
			stand = append(stand, k.Key)
		}
	}

	return stand, nil
}

// standing is how many keys are marked.
func (s *backlogStore) standing() int {
	n := 0
	for _, marked := range s.marked {
		if marked {
			n++
		}
	}

	return n
}

func (s *backlogStore) Evict(context.Context, time.Duration) error {
	s.steps = append(s.steps, "evict")

	return nil
}

func (s *backlogStore) EvictSuperseded(context.Context) error {
	s.steps = append(s.steps, "superseded")

	return s.superseded
}

func (s *backlogStore) EvictUnderPressure(context.Context) (ceph.PressureReport, error) {
	s.steps = append(s.steps, "pressure")

	if len(s.pressure) == 0 {
		return roomInPool, s.pressureErr
	}

	report := s.pressure[0]
	if len(s.pressure) > 1 {
		s.pressure = s.pressure[1:]

		return report, nil
	}

	return report, s.pressureErr
}

// since is what the store was asked after the first n steps.
func (s *backlogStore) since(n int) []string { return s.steps[n:] }

// newBacklog is a store holding the caches of n closed pull requests of acme/api, and the plane
// that says they closed.
func newBacklog(now time.Time, n, budget int) (*backlogStore, *closedPlane) {
	store := &backlogStore{budget: budget, marked: map[string]bool{}}
	answer := nodeapi.ClosedPullRequestsResponse{AsOf: now, Whole: true}

	for i := range int64(n) {
		answer.Numbers = append(answer.Numbers, i+1)
		store.report.Keys = append(store.report.Keys, ceph.KeyGenerations{
			Key: prKeyOf(i + 1), Current: fmt.Sprintf("billet-cache/cache-g-%d-x", i), LastUsed: now.Add(-3 * time.Hour),
		})
	}

	return store, &closedPlane{answers: map[string]nodeapi.ClosedPullRequestsResponse{"acme/api": answer}}
}

func fullPassOf(t *testing.T, store *backlogStore, plane *closedPlane, left marksLeft) marksLeft {
	t.Helper()

	return left.afterFullPass(evictPass(t.Context(), store, func(context.Context) error { return nil },
		make(chan struct{}, 1), quotaNamespace, plane, slog.New(slog.DiscardHandler)))
}

func sweepOf(t *testing.T, store *backlogStore, plane *closedPlane, left marksLeft) marksLeft {
	t.Helper()

	return sweepPass(t.Context(), store, quotaNamespace, plane, left, slog.New(slog.DiscardHandler))
}

// A BACKLOG LARGER THAN ONE PASS'S BUDGET IS MARKED SWEEP AFTER SWEEP (#2712), through the loop
// the node runs, well before the next full pass; and once a pass finishes, no later sweep marks.
func TestABacklogOfMarksIsFinishedByTheSweeps(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		store, plane := newBacklog(time.Now(), 7, 2)
		log := slog.New(slog.DiscardHandler)

		var left marksLeft

		done := make(chan struct{})
		go func() {
			defer close(done)
			runEviction(ctx, func() {
				left = left.afterFullPass(evictPass(ctx, store, func(context.Context) error { return nil },
					make(chan struct{}, 1), quotaNamespace, plane, log))
			}, func() {
				left = sweepPass(ctx, store, quotaNamespace, plane, left, log)
			})
		}()

		// THE FULL PASS MARKS TWO, and three sweeps the other five.
		time.Sleep(3*supersededSweepEvery + time.Minute)
		synctest.Wait()

		if store.standing() != 7 {
			t.Errorf("%d of 7 keys are marked after three sweeps", store.standing())
		}

		before := len(store.steps)

		time.Sleep(3 * supersededSweepEvery)
		synctest.Wait()

		after := store.since(before)
		if want := []string{"superseded", "pressure", "superseded", "pressure", "superseded", "pressure"}; !slices.Equal(after, want) {
			t.Errorf("the sweeps after a finished pass did %v, want %v", after, want)
		}

		cancel()
		<-done
	})
}

// A SWEEP MARKS AFTER THE PRESSURE SWEEP, AND ONLY WITH ROOM IN THE POOL AND THE LOCK NOT IN
// DOUBT (#2712), when the next sweep must not wait for it; what is left stays left.
func TestASweepMarksOnlyWithRoomInThePool(t *testing.T) {
	t.Parallel()

	short := ceph.PressureReport{Read: true, Fill: 0.9, Target: 0.75, Threshold: 0.75}
	took := short
	took.Evicted = 9
	doubtful := took
	doubtful.LockInDoubt = true

	for name, tc := range map[string]struct {
		pressure    []ceph.PressureReport
		pressureErr error
		superseded  error
		marks       bool
	}{
		"room": {marks: true},
		// A SUPERSEDED SWEEP OUT OF ITS BUDGET, as every one is while a backlog stands.
		"room, the sweep out of its budget": {superseded: errors.New("ceph: the cache lock was held 31s in all"), marks: true},
		"room once pressure took some":      {pressure: []ceph.PressureReport{took, roomInPool}, marks: true},
		"short, with nothing to take":       {pressure: []ceph.PressureReport{short}},
		"a fill nobody read": {pressure: []ceph.PressureReport{{Target: 0.75, Threshold: 0.75}},
			pressureErr: errors.New("no monitors")},
		"a fill nobody read after a short one": {pressure: []ceph.PressureReport{took, {Target: 0.75, Threshold: 0.75}},
			pressureErr: errors.New("no monitors")},
		"pressure's lock in doubt": {pressure: []ceph.PressureReport{doubtful}},
		"the superseded sweep's lock in doubt": {
			superseded: fmt.Errorf("ceph: eviction stopped, %w", ceph.ErrCacheLockMayBeHeld)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store, plane := newBacklog(time.Now(), 5, 2)
			left := fullPassOf(t, store, plane, marksLeft{})

			store.pressure, store.pressureErr, store.superseded = tc.pressure, tc.pressureErr, tc.superseded
			before := len(store.steps)
			left = sweepOf(t, store, plane, left)
			steps := store.since(before)

			if marked := steps[len(steps)-1] == "mark"; marked != tc.marks || slices.Contains(steps[:len(steps)-1], "mark") {
				t.Errorf("the sweep did %v, want marking last %v", steps, tc.marks)
			}

			if !left.due {
				t.Error("the sweep forgot the marks left")
			}
		})
	}
}

// MARKING THAT WAITS PAST WHEN THE NEXT SWEEP IS DUE IS STOPPED THEN (#2712), what is left kept:
// its own budget does not count its waits for the lock.
func TestASweepsMarkingEndsWhenTheNextSweepIsDue(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		store, plane := newBacklog(time.Now(), 5, 2)
		left := fullPassOf(t, store, plane, marksLeft{})

		store.slow = 3 * supersededSweepEvery
		began := time.Now()

		if left = sweepOf(t, store, plane, left); !left.due {
			t.Error("a marking that was stopped forgot the backlog")
		}

		if took := time.Since(began); took != supersededSweepEvery {
			t.Errorf("the sweep took %s, want it over when the next is due", took)
		}
	})
}

// A REPOSITORY THE PLANE COULD NOT ANSWER FOR PARTWAY IS UNFINISHED, NOT DONE (#2712), so the
// sweeps go on once it can; and one refused for good holds them no longer than to the next full pass.
func TestABacklogOutlivesAnAnswerThatCouldNotBeTold(t *testing.T) {
	t.Parallel()

	store, plane := newBacklog(time.Now(), 5, 2)
	left := fullPassOf(t, store, plane, marksLeft{})

	plane.errs = map[string]error{"acme/api": errors.New("GitHub throttled this deployment's App")}

	left = sweepOf(t, store, plane, left)
	if !left.due || store.standing() != 2 {
		t.Fatalf("after an answer that could not be told, due is %v with %d marked, want the backlog left at 2",
			left.due, store.standing())
	}

	if refused := fullPassOf(t, store, plane, left); refused.due {
		t.Error("a repository still refused at the next full pass keeps the sweeps marking")
	}

	// A NODE NOT YET REGISTERED ASKS NOTHING, which says nothing of the backlog either.
	plane.errs, plane.version = nil, nodeapi.VersionClosedPullRequests-1
	if left = sweepOf(t, store, plane, left); !left.due {
		t.Error("a sweep that asked the plane nothing forgot the backlog")
	}

	plane.version = 0
	left = sweepOf(t, store, plane, left)
	left = sweepOf(t, store, plane, left)

	if left.due || store.standing() != 5 {
		t.Errorf("due is %v with %d of 5 marked, want the backlog finished", left.due, store.standing())
	}
}

// MARKING THAT FAILED LEAVES WHAT WAS LEFT (#2712), in a sweep and in a full pass alike, and a
// full pass that failed with nothing left before it asks nothing of the sweeps.
func TestAFailedMarkingKeepsWhatWasLeft(t *testing.T) {
	t.Parallel()

	store, plane := newBacklog(time.Now(), 5, 2)
	left := fullPassOf(t, store, plane, marksLeft{})

	store.fails = errors.Join(ceph.ErrQuotaMarkBudget, errors.New("release the cache lock: refused"))

	if left = sweepOf(t, store, plane, left); !left.due {
		t.Error("a sweep whose marking failed forgot the backlog")
	}

	if left = fullPassOf(t, store, plane, left); !left.due {
		t.Error("a full pass whose marking failed forgot the backlog")
	}

	if fresh := fullPassOf(t, store, plane, marksLeft{}); fresh.due {
		t.Error("a full pass that failed with nothing left before it has the sweeps mark")
	}
}

// WHAT A SWEEP CANNOT JUDGE KEEPS ITS MARK (#2712), under a quota too: a repository's list unread,
// or cut short past a pull request it named before, undoes nothing of the backlog and leaves it
// unfinished.
func TestASweepThatCannotJudgeUndoesNothing(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]func(*closedPlane){
		"unread": func(p *closedPlane) { p.errs = map[string]error{"acme/api": errors.New("throttled")} },
		"cut short": func(p *closedPlane) {
			p.answers = map[string]nodeapi.ClosedPullRequestsResponse{"acme/api": {AsOf: time.Now(), Numbers: []int64{5}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store, plane := newBacklog(time.Now(), 5, 2)
			store.quotas = map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 50 << 30}
			whole := plane.answers

			left := fullPassOf(t, store, plane, marksLeft{})
			first := []string{prKeyOf(1), prKeyOf(2)}

			answer(plane)

			left = sweepOf(t, store, plane, left)
			for _, key := range first {
				if !store.marked[key] {
					t.Errorf("the sweep withdrew the mark of %s, which it could not judge", key)
				}
			}

			if !left.due {
				t.Fatal("the sweep forgot the backlog it could not judge")
			}

			plane.answers, plane.errs = whole, nil
			left = sweepOf(t, store, plane, left)
			left = sweepOf(t, store, plane, left)

			if left.due || store.standing() != 5 {
				t.Errorf("due is %v with %d of 5 marked, want the backlog finished", left.due, store.standing())
			}
		})
	}
}

// A QUOTA'S BACKLOG OUTLIVES A COUNT THAT FAILED (#2712), which judges no quota.
func TestAQuotasBacklogOutlivesAFailedCount(t *testing.T) {
	t.Parallel()

	store, _ := newBacklog(time.Now(), 5, 2)
	store.quotas = map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 1 << 30}
	store.count.Bytes = map[string]int64{}
	for _, k := range store.report.Keys {
		store.count.Bytes[k.Key] = 1 << 30
	}

	left := fullPassOf(t, store, &closedPlane{}, marksLeft{})
	if !left.due || store.standing() != 2 {
		t.Fatalf("due is %v with %d marked after the full pass, want 2 of the 4 past the quota", left.due, store.standing())
	}

	store.countErr = errors.New("rbd du did not answer")
	if left = sweepOf(t, store, &closedPlane{}, left); !left.due || store.standing() != 2 {
		t.Fatalf("due is %v with %d marked after a count that failed, want the 2 kept and the rest due", left.due, store.standing())
	}

	store.countErr = nil
	if left = sweepOf(t, store, &closedPlane{}, left); left.due || store.standing() != 4 {
		t.Errorf("due is %v with %d marked, want the 4 past the quota", left.due, store.standing())
	}
}

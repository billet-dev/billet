package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// backlogStore is a store whose marking stops after budget new marks, as the Ceph store's does
// after its minute, recording every step a pass or a sweep takes of it.
type backlogStore struct {
	quotaHolder
	budget int
	marked map[string]bool
	steps  []string
	// short says the pool is past its fill threshold with nothing pressure can take.
	short bool
	// fails fails the marking.
	fails error
}

func (s *backlogStore) SetQuotaMarks(_ context.Context, _ []string, take []ceph.QuotaMark) ([]string, error) {
	s.steps = append(s.steps, "mark")
	if s.fails != nil {
		return nil, s.fails
	}

	var stand []string

	wrote := 0
	for _, m := range take {
		switch {
		case m.Leave:
			continue
		case s.marked[m.Key]:
		case wrote == s.budget:
			return stand, errors.Join(ceph.ErrQuotaMarkBudget, nil)
		default:
			s.marked[m.Key] = true
			wrote++
		}

		stand = append(stand, m.Key)
	}

	return stand, nil
}

func (s *backlogStore) Evict(context.Context, time.Duration) error {
	s.steps = append(s.steps, "evict")

	return nil
}

func (s *backlogStore) EvictSuperseded(context.Context) error {
	s.steps = append(s.steps, "superseded")

	return nil
}

func (s *backlogStore) EvictUnderPressure(context.Context) (ceph.PressureReport, error) {
	s.steps = append(s.steps, "pressure")

	report := ceph.PressureReport{Read: true, Fill: 0.5, Target: 0.75, Threshold: 0.75, CeilingRead: true, Ceiling: 0.9}
	if s.short {
		report.Fill = 0.9
	}

	return report, nil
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

		if len(store.marked) != 7 {
			t.Errorf("%d of 7 keys are marked after three sweeps", len(store.marked))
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

// A SWEEP MARKS AFTER THE PRESSURE SWEEP, AND NOT WHILE THE POOL IS SHORT OF ROOM (#2712), when
// the next sweep must not wait for it; what is left stays left.
func TestASweepMarksOnlyOnceThePoolHasRoom(t *testing.T) {
	t.Parallel()

	store, plane := newBacklog(time.Now(), 5, 2)
	left := fullPassOf(t, store, plane, marksLeft{})

	store.short = true
	before := len(store.steps)
	left = sweepOf(t, store, plane, left)

	if got := store.since(before); !slices.Equal(got, []string{"superseded", "pressure"}) {
		t.Errorf("a sweep of a pool short of room did %v, want no marking", got)
	}

	if !left.due {
		t.Fatal("a sweep that marked nothing forgot the marks left")
	}

	store.short = false
	before = len(store.steps)
	sweepOf(t, store, plane, left)

	if got := store.since(before); !slices.Equal(got, []string{"superseded", "pressure", "mark"}) {
		t.Errorf("a sweep of a pool with room did %v, want the marking last", got)
	}
}

// A REPOSITORY THE PLANE COULD NOT ANSWER FOR PARTWAY IS UNFINISHED, NOT DONE (#2712), so the
// sweeps go on once it can; and one refused for good holds them no longer than to the next full pass.
func TestABacklogOutlivesAnAnswerThatCouldNotBeTold(t *testing.T) {
	t.Parallel()

	store, plane := newBacklog(time.Now(), 5, 2)
	left := fullPassOf(t, store, plane, marksLeft{})

	plane.errs = map[string]error{"acme/api": errors.New("GitHub throttled this deployment's App")}

	left = sweepOf(t, store, plane, left)
	if !left.due || len(store.marked) != 2 {
		t.Fatalf("after an answer that could not be told, due is %v with %d marked, want the backlog left at 2",
			left.due, len(store.marked))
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

	if left.due || len(store.marked) != 5 {
		t.Errorf("due is %v with %d of 5 marked, want the backlog finished", left.due, len(store.marked))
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

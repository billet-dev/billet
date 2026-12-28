package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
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
	// mu guards marked and steps, which a test reads while the node's loop still runs.
	mu     sync.Mutex
	marked map[string]bool
	steps  []string
	// pressure is what the pool's pressure sweeps answer, the last for every one after it; none
	// is a pool with room.
	pressure    []ceph.PressureReport
	pressureErr error
	// superseded is what the superseded sweep answers, and fails fails the marking.
	superseded, fails error
	// took is how long a pressure sweep lasts, and slow how long the marking waits for the lock before it begins.
	took, slow time.Duration
	// indexing is how long the index takes to read.
	indexing time.Duration
}

func (s *backlogStore) KeyGenerations(ctx context.Context) (ceph.GenerationReport, error) {
	time.Sleep(s.indexing)

	return s.quotaHolder.KeyGenerations(ctx)
}

var roomInPool = ceph.PressureReport{Read: true, Fill: 0.5, Target: 0.75, Threshold: 0.75, CeilingRead: true, Ceiling: 0.9}

func (s *backlogStore) SetQuotaMarks(ctx context.Context, scopes []string, take []ceph.QuotaMark) ([]string, error) {
	s.step("mark")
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

	s.mu.Lock()
	defer s.mu.Unlock()

	var stand []string

	wrote := 0
	for _, k := range s.report.Keys {
		// WITH NO SCOPES THE KEYS TAKEN ALONE, as the store.
		if len(scopes) == 0 && !wanted[k.Key] {
			continue
		}

		if leave[k.Key] || len(scopes) > 0 && !slices.ContainsFunc(scopes, func(scope string) bool { return strings.HasPrefix(k.Key, scope) }) {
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
	s.mu.Lock()
	defer s.mu.Unlock()

	n := 0
	for _, marked := range s.marked {
		if marked {
			n++
		}
	}

	return n
}

func (s *backlogStore) Evict(context.Context, time.Duration) error {
	s.step("evict")

	return nil
}

func (s *backlogStore) EvictSuperseded(context.Context) error {
	s.step("superseded")

	return s.superseded
}

func (s *backlogStore) EvictUnderPressure(context.Context) (ceph.PressureReport, error) {
	s.step("pressure")
	time.Sleep(s.took)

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
func (s *backlogStore) since(n int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.steps[n:])
}

func (s *backlogStore) step(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.steps = append(s.steps, name)
}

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

func fullPassOf(t *testing.T, store *backlogStore, plane *closedPlane, left []string) []string {
	t.Helper()

	return evictPass(t.Context(), store, func(context.Context) error { return nil },
		make(chan struct{}, 1), quotaNamespace, plane, slog.New(slog.DiscardHandler)).left(left)
}

func sweepOf(t *testing.T, store *backlogStore, plane *closedPlane, left []string) []string {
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

		var left []string

		done := make(chan struct{})
		go func() {
			defer close(done)
			runEviction(ctx, func() {
				left = evictPass(ctx, store, func(context.Context) error { return nil },
					make(chan struct{}, 1), quotaNamespace, plane, log).left(left)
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

		before := len(store.since(0))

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
		"room, with pressure's lock in doubt": {pressure: []ceph.PressureReport{{Read: true, Fill: 0.5, Threshold: 0.75,
			LockInDoubt: true}}},
		"the superseded sweep's lock in doubt": {
			superseded: fmt.Errorf("ceph: eviction stopped, %w", ceph.ErrCacheLockMayBeHeld)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store, plane := newBacklog(time.Now(), 5, 2)
			left := fullPassOf(t, store, plane, nil)

			store.pressure, store.pressureErr, store.superseded = tc.pressure, tc.pressureErr, tc.superseded
			before := len(store.since(0))
			left = sweepOf(t, store, plane, left)
			steps := store.since(before)

			if marked := steps[len(steps)-1] == "mark"; marked != tc.marks || slices.Contains(steps[:len(steps)-1], "mark") {
				t.Errorf("the sweep did %v, want marking last %v", steps, tc.marks)
			}

			if len(left) == 0 {
				t.Error("the sweep forgot the marks left")
			}
		})
	}
}

// MARKING HAS A LIMIT OF ITS OWN (#2712), its waits for the lock included, so a sweep that began
// behind a long full pass, with the next due already, holds that one no longer; what is left is kept.
func TestASweepsMarkingIsBounded(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		store, plane := newBacklog(time.Now(), 5, 2)
		left := fullPassOf(t, store, plane, nil)

		store.took, store.slow = 4*time.Minute, 3*supersededSweepEvery
		began := time.Now()

		if left = sweepOf(t, store, plane, left); len(left) == 0 {
			t.Error("a marking that was stopped forgot the backlog")
		}

		if took := time.Since(began) - store.took; took != goOnLimit {
			t.Errorf("the marking took %s, want it stopped at %s", took, goOnLimit)
		}
	})
}

// A NODE NOT REGISTERED YET LEAVES THE BACKLOG (#2712), having waited for its registration and
// asked nothing.
func TestASweepOfAnUnregisteredNodeKeepsTheBacklog(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		store, plane := newBacklog(time.Now(), 5, 2)
		left := fullPassOf(t, store, plane, nil)
		before := len(store.since(0))
		began := time.Now()

		got := sweepPass(t.Context(), store, quotaNamespace, unregisteredPlane{t}, left, slog.New(slog.DiscardHandler))
		if !slices.Equal(got, left) || slices.Contains(store.since(before), "mark") {
			t.Errorf("the sweep did %v and left %v, want no marking and %v", store.since(before), got, left)
		}

		if waited := time.Since(began); waited != goOnAsking {
			t.Errorf("the sweep waited %s for the registration", waited)
		}
	})
}

// unregisteredPlane is a node's client before it has registered.
type unregisteredPlane struct{ t *testing.T }

func (unregisteredPlane) WireVersion() int { return 0 }

func (p unregisteredPlane) ClosedPullRequests(context.Context, string, string) (nodeapi.ClosedPullRequestsResponse, error) {
	p.t.Error("a node not registered asked the plane")

	return nodeapi.ClosedPullRequestsResponse{}, errors.New("not registered")
}

// slowPlane answers for acme/api alone, and holds every other question until its asker gives up.
type slowPlane struct {
	*closedPlane
	order []string
}

func (p *slowPlane) ClosedPullRequests(ctx context.Context, owner, repository string,
) (nodeapi.ClosedPullRequestsResponse, error) {
	p.order = append(p.order, repository)
	if repository == "api" {
		return p.closedPlane.ClosedPullRequests(ctx, owner, repository)
	}

	<-ctx.Done()

	return nodeapi.ClosedPullRequestsResponse{}, ctx.Err()
}

// REPOSITORIES SLOW TO ANSWER NEVER KEEP THE OTHERS FROM BEING MARKED (#2712), however many come
// first: what was answered is marked in the same sweep, and the slow go last in the next.
func TestSlowRepositoriesDoNotStarveTheRest(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		store, plane := newBacklog(time.Now(), 3, 9)

		var retiring []string
		for _, slow := range []string{"a1", "a2", "a3", "a4"} {
			store.report.Keys = append(store.report.Keys, ceph.KeyGenerations{Key: refKeyOf("acme/"+slow, "e"),
				Current: "billet-cache/cache-g-60-x", LastUsed: time.Now().Add(-3 * time.Hour)})
			retiring = append(retiring, quotaNamespace+".scoped/untrusted/acme/"+slow+"/")
		}

		retiring = append(retiring, quotaNamespace+".scoped/untrusted/acme/api/")
		asker := &slowPlane{closedPlane: plane}

		for range 2 {
			began := time.Now()
			retiring = sweepPass(t.Context(), store, quotaNamespace, asker, retiring, slog.New(slog.DiscardHandler))

			if took := time.Since(began); took > goOnLimit {
				t.Errorf("a sweep took %s, past its limit", took)
			}
		}

		if store.standing() != 3 {
			t.Errorf("%d of the 3 keys answered for are marked after two sweeps; asked %v", store.standing(), asker.order)
		}

		if len(retiring) != 4 || slices.ContainsFunc(retiring, func(s string) bool { return strings.Contains(s, "/api/") }) {
			t.Errorf("left is %v, want the four slow repositories alone", retiring)
		}
	})
}

// timedPlane answers for each repository after its own time, or its asker's end.
type timedPlane struct {
	*closedPlane
	takes map[string]time.Duration
}

func (p timedPlane) ClosedPullRequests(ctx context.Context, owner, repository string,
) (nodeapi.ClosedPullRequestsResponse, error) {
	select {
	case <-ctx.Done():
		return nodeapi.ClosedPullRequestsResponse{}, ctx.Err()
	case <-time.After(p.takes[repository]):
		return p.closedPlane.ClosedPullRequests(ctx, owner, repository)
	}
}

// A REPOSITORY WHOSE QUESTION THE OTHERS' TIME CUT SHORT IS ASKED FIRST IN THE NEXT SWEEP (#2712), or
// the same order would cut it short every time.
func TestAQuestionCutShortGoesFirstTheNextTime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		store, plane := newBacklog(time.Now(), 3, 9)
		// QUICK, BUT NEVER WHOLE, so it is asked in every sweep.
		plane.answers["acme/quick"] = nodeapi.ClosedPullRequestsResponse{AsOf: time.Now()}

		var retiring []string
		for _, name := range []string{"slow1", "slow2", "quick"} {
			store.report.Keys = append(store.report.Keys, ceph.KeyGenerations{Key: refKeyOf("acme/"+name, "e"),
				Current: "billet-cache/cache-g-60-x", LastUsed: time.Now().Add(-3 * time.Hour)})
			retiring = append(retiring, quotaNamespace+".scoped/untrusted/acme/"+name+"/")
		}

		retiring = append(retiring, quotaNamespace+".scoped/untrusted/acme/api/")
		asker := timedPlane{plane, map[string]time.Duration{
			"slow1": time.Hour, "slow2": time.Hour, "quick": 10 * time.Second, "api": 25 * time.Second}}

		for range 2 {
			retiring = sweepPass(t.Context(), store, quotaNamespace, asker, retiring, slog.New(slog.DiscardHandler))
		}

		if store.standing() != 3 || len(retiring) != 3 {
			t.Errorf("%d of 3 marked and %v left after two sweeps, want all and the three others", store.standing(), retiring)
		}
	})
}

// A SLOW INDEX TAKES NOTHING FROM THE TIME TO ASK IN (#2712).
func TestASlowIndexLeavesTheQuestionsTheirTime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		store, plane := newBacklog(time.Now(), 3, 9)
		store.indexing = goOnAsking + 5*time.Second

		left := sweepOf(t, store, plane, []string{quotaNamespace + ".scoped/untrusted/acme/api/"})
		if store.standing() != 3 || len(left) > 0 {
			t.Errorf("%d of 3 marked and %v left behind a slow index, want all", store.standing(), left)
		}
	})
}

// A REPOSITORY IS ASKED ABOUT ONCE A SWEEP (#2712), its trusted and untrusted caches marked alike.
func TestASweepAsksOfARepositoryOnce(t *testing.T) {
	t.Parallel()

	store, plane := newBacklog(time.Now(), 2, 9)
	for _, k := range slices.Clone(store.report.Keys) {
		k.Key = strings.Replace(k.Key, "/untrusted/", "/trusted/", 1)
		store.report.Keys = append(store.report.Keys, k)
	}

	left := sweepOf(t, store, plane, []string{
		quotaNamespace + ".scoped/untrusted/acme/api/", quotaNamespace + ".scoped/trusted/acme/api/"})
	if store.standing() != 4 || len(left) > 0 || len(plane.asked) != 1 {
		t.Errorf("%d of 4 marked, %v left and the plane asked %v, want all with one question",
			store.standing(), left, plane.asked)
	}
}

// AN INDEX RECORD NOBODY COULD READ MAY BE A KEY OF THE BACKLOG (#2712), which is not finished then.
func TestAnUnreadableRecordKeepsTheBacklog(t *testing.T) {
	t.Parallel()

	store, plane := newBacklog(time.Now(), 3, 2)
	left := fullPassOf(t, store, plane, nil)
	store.report.Unreadable = 1

	if left = sweepOf(t, store, plane, left); len(left) == 0 || store.standing() != 3 {
		t.Fatalf("left is %v with %d of 3 marked, want the readable marked and the backlog kept", left, store.standing())
	}

	// NOR WHEN EVERY RECORD OF IT IS UNREADABLE, so that no key names it.
	readable := store.report.Keys
	store.report.Keys = nil

	if left = sweepOf(t, store, plane, left); len(left) == 0 {
		t.Fatal("a repository none of whose records could be read was forgotten")
	}

	store.report.Keys, store.report.Unreadable = readable, 0
	if left = sweepOf(t, store, plane, left); len(left) > 0 {
		t.Errorf("left is %v once every record was read, want none", left)
	}
}

// A REPOSITORY THE PLANE COULD NOT ANSWER FOR PARTWAY IS UNFINISHED, NOT DONE (#2712), so the
// sweeps go on once it can; and one refused for good holds them no longer than to the next full pass.
func TestABacklogOutlivesAnAnswerThatCouldNotBeTold(t *testing.T) {
	t.Parallel()

	store, plane := newBacklog(time.Now(), 5, 2)
	left := fullPassOf(t, store, plane, nil)

	plane.errs = map[string]error{"acme/api": errors.New("GitHub throttled this deployment's App")}

	left = sweepOf(t, store, plane, left)
	if len(left) == 0 || store.standing() != 2 {
		t.Fatalf("after an answer that could not be told, a backlog left is %v with %d marked, want the backlog left at 2",
			len(left) > 0, store.standing())
	}

	if refused := fullPassOf(t, store, plane, left); len(refused) > 0 {
		t.Error("a repository still refused at the next full pass keeps the sweeps marking")
	}

	// A PLANE TOO OLD TO SAY IS ASKED NOTHING, which says nothing of the backlog either.
	plane.errs, plane.version = nil, nodeapi.VersionClosedPullRequests-1
	if left = sweepOf(t, store, plane, left); len(left) == 0 {
		t.Error("a sweep that asked the plane nothing forgot the backlog")
	}

	plane.version = 0
	left = sweepOf(t, store, plane, left)
	left = sweepOf(t, store, plane, left)

	if len(left) > 0 || store.standing() != 5 {
		t.Errorf("a backlog left is %v with %d of 5 marked, want the backlog finished", len(left) > 0, store.standing())
	}
}

// MARKING THAT FAILED LEAVES WHAT WAS LEFT (#2712), in a sweep and in a full pass alike, and a
// full pass that failed with nothing left before it asks nothing of the sweeps.
func TestAFailedMarkingKeepsWhatWasLeft(t *testing.T) {
	t.Parallel()

	store, plane := newBacklog(time.Now(), 5, 2)
	left := fullPassOf(t, store, plane, nil)

	store.fails = errors.Join(ceph.ErrQuotaMarkBudget, errors.New("release the cache lock: refused"))

	if left = sweepOf(t, store, plane, left); len(left) == 0 {
		t.Error("a sweep whose marking failed forgot the backlog")
	}

	if left = fullPassOf(t, store, plane, left); len(left) == 0 {
		t.Error("a full pass whose marking failed forgot the backlog")
	}

	if fresh := fullPassOf(t, store, plane, nil); len(fresh) > 0 {
		t.Error("a full pass that failed with nothing left before it has the sweeps mark")
	}
}

// A SWEEP ONLY ADDS MARKS (#2712), under a quota too: what it cannot judge, GitHub's list unread or
// cut short or its plane too old to say, keeps its mark and leaves the backlog unfinished; and it takes
// nothing for a quota, though the caches going would put the repository past it if counted.
func TestASweepOnlyAddsMarks(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]func(*closedPlane){
		"unread": func(p *closedPlane) { p.errs = map[string]error{"acme/api": errors.New("throttled")} },
		"cut short": func(p *closedPlane) {
			p.answers = map[string]nodeapi.ClosedPullRequestsResponse{"acme/api": {AsOf: time.Now(), Numbers: []int64{5}}}
		},
		"a plane too old to say": func(p *closedPlane) { p.version = nodeapi.VersionClosedPullRequests - 1 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			now := time.Now()
			store, plane := newBacklog(now, 5, 2)
			whole := plane.answers

			// AN OPEN PULL REQUEST'S CACHE, the oldest, and each cache 8 GiB of a quota of 10.
			open := prKeyOf(99)
			store.report.Keys = append(store.report.Keys, ceph.KeyGenerations{
				Key: open, Current: "billet-cache/cache-g-99-x", LastUsed: now.Add(-9 * time.Hour)})
			store.quotas = map[string]int64{quotaNamespace + ".scoped/untrusted/acme/api/": 10 << 30}
			store.count.Bytes = map[string]int64{}
			for _, k := range store.report.Keys {
				store.count.Bytes[k.Key] = 8 << 30
			}

			left := fullPassOf(t, store, plane, nil)

			answer(plane)

			left = sweepOf(t, store, plane, left)
			if !store.marked[prKeyOf(1)] || !store.marked[prKeyOf(2)] {
				t.Errorf("the sweep withdrew a mark it could not judge: %v", store.marked)
			}

			if len(left) == 0 {
				t.Fatal("the sweep forgot the backlog it could not judge")
			}

			plane.answers, plane.errs, plane.version = whole, nil, 0
			left = sweepOf(t, store, plane, left)
			left = sweepOf(t, store, plane, left)

			if len(left) > 0 || store.standing() != 5 {
				t.Errorf("a backlog left is %v with %d marked, want the 5 closed", len(left) > 0, store.standing())
			}

			if store.marked[open] {
				t.Error("a sweep took an open pull request's cache")
			}
		})
	}
}

// ANOTHER NODE'S MARKS STAND (#2712), in the same repository and in others: two nodes going on
// with one pool, each knowing only its own backlog, end with every closed pull request's cache marked.
func TestTwoNodesGoingOnUndoNothingOfEachOthers(t *testing.T) {
	t.Parallel()

	store, plane := newBacklog(time.Now(), 6, 2)
	other := refKeyOf("acme/web", "e")
	store.report.Keys = append(store.report.Keys, ceph.KeyGenerations{
		Key: other, Current: "billet-cache/cache-g-50-x", LastUsed: time.Now().Add(-3 * time.Hour)})
	store.marked[other] = true

	// ONE OF THE SAME REPOSITORY TOO, of no pull request, though nothing marks such a key today.
	branch := quotaNamespace + ".scoped/untrusted/acme/api/any/sticky/npm"
	store.report.Keys = append(store.report.Keys, ceph.KeyGenerations{
		Key: branch, Current: "billet-cache/cache-g-51-x", LastUsed: time.Now().Add(-3 * time.Hour)})
	store.marked[branch] = true
	store.quotas = map[string]int64{quotaNamespace + ".scoped/untrusted/acme/web/": 50 << 30}

	api := []string{quotaNamespace + ".scoped/untrusted/acme/api/"}
	refused := &closedPlane{errs: map[string]error{"acme/api": errors.New("refused")}}

	first := sweepOf(t, store, plane, api)
	second := sweepOf(t, store, refused, api)
	first = sweepOf(t, store, plane, first)
	second = sweepOf(t, store, refused, second)
	first = sweepOf(t, store, plane, first)

	if len(first) > 0 || len(second) == 0 || store.standing() != 8 {
		t.Errorf("%d marked, the first node left %v and the second %v; want all 6 and the two others kept",
			store.standing(), first, second)
	}

	// NOBODY IS ASKED ABOUT A REPOSITORY THAT IS NOT PART OF THE BACKLOG.
	if slices.Contains(plane.asked, "acme/web") {
		t.Errorf("the plane was asked about %v", plane.asked)
	}
}

// A SWEEP CUT OFF WHILE IT ASKS KEEPS EVERY REPOSITORY IT NEVER REACHED (#2712).
func TestASweepCutOffWhileAskingKeepsTheRest(t *testing.T) {
	t.Parallel()

	store, _ := newBacklog(time.Now(), 2, 2)
	web := refKeyOf("acme/web", "e")
	store.report.Keys = append(store.report.Keys, ceph.KeyGenerations{
		Key: web, Current: "billet-cache/cache-g-50-x", LastUsed: time.Now().Add(-3 * time.Hour)})
	retiring := []string{quotaNamespace + ".scoped/untrusted/acme/api/", quotaNamespace + ".scoped/untrusted/acme/web/"}

	ctx, cancel := context.WithCancel(t.Context())
	left := goOnRetiring(ctx, store, quotaNamespace, time.Now(), cutOffPlane{cancel}, retiring, slog.New(slog.DiscardHandler))

	if !slices.Equal(left, retiring) {
		t.Errorf("a sweep cut off at its first question leaves %v, want both repositories", left)
	}
}

// cutOffPlane is a plane whose first question outlives the sweep.
type cutOffPlane struct{ cancel context.CancelFunc }

func (cutOffPlane) WireVersion() int { return nodeapi.VersionClosedPullRequests }

func (p cutOffPlane) ClosedPullRequests(ctx context.Context, _, _ string) (nodeapi.ClosedPullRequestsResponse, error) {
	p.cancel()

	return nodeapi.ClosedPullRequestsResponse{}, ctx.Err()
}

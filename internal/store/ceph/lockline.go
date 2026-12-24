package ceph

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// lockLine is this process's own line for the cache index lock. It decides who asks Ceph
// for the lock and never who has it.
//
// THE LOCK ITSELF HAS NO ORDER. Every waiter asked again each cacheLockRetryDelay and
// whoever asked at the right moment had it, so an eviction pass that let it go every few
// seconds took it back ahead of the clones jobs waited on: 51 waits past 15 seconds in
// ten minutes, every holder this same process (the reference deployment, 2026-12-24). A
// waiter on another node is still seen only by the gap eviction leaves.
type lockLine struct {
	mu sync.Mutex
	// turns are everyone in the line, whether waiting or asking, and holding is the one
	// that has the lock, no longer among them.
	turns   []*lockTurn
	holding *lockTurn
	// still is when the line last moved: when it stopped being empty, or a hold ended.
	still time.Time
	// changed is closed, and made again, whenever any of these change.
	changed chan struct{}

	stats map[string]*lockUse
	since time.Time
}

// lockTurn is one operation's place in the line.
type lockTurn struct {
	op      string
	class   lockClass
	arrived time.Time
	// held is when it took the lock, and patient whether it had waited lockPatience by then.
	held    time.Time
	patient bool
}

// lockClass orders the line, the lowest first.
type lockClass int

const (
	// lockPastPatience is any turn that has waited lockPatience.
	lockPastPatience lockClass = iota
	// lockForClone is what a job is waiting for before it goes on.
	lockForClone
	lockForJob
	// lockForUpkeep is eviction, its sweeps and the index's own bookkeeping.
	lockForUpkeep
)

// lockPatience is how long a turn waits by its class. Past it a turn goes by when it
// arrived, ahead of every one that has waited less, so nothing starves: upkeep that never
// ran would let the pool fill, which costs every job its cache.
const lockPatience = 10 * time.Second

// lockAskAlone is how long only the first in the line asks Ceph. Past it, with nobody of
// this process holding the lock, every operation a job makes asks for itself: what keeps
// the first from it is outside this process, and taking turns at it would have a store
// that does not answer fail them one after another, and a lock whose holder died be
// watched by one alone, whose time can end before CacheLockStaleAfter's proof does.
const lockAskAlone = 2 * time.Second

// lockLineRecheck is how often a waiter looks at the line though nothing changed it, since
// lockPatience and lockAskAlone pass by themselves.
const lockLineRecheck = 250 * time.Millisecond

// lockUse is what one kind of operation did with the lock since it was last logged.
type lockUse struct {
	holds             int
	held, longestHeld time.Duration
	longestWaited     time.Duration
}

// lockUseEvery is how often what the lock was used for is logged.
const lockUseEvery = 10 * time.Minute

func (l *lockLine) enter(op string, class lockClass) *lockTurn {
	l.mu.Lock()
	defer l.mu.Unlock()

	turn := &lockTurn{op: op, class: class, arrived: time.Now()}
	if len(l.turns) == 0 && l.holding == nil {
		l.still = turn.arrived
	}
	l.turns = append(l.turns, turn)
	l.wake()

	return turn
}

// took records that turn has the lock.
func (l *lockLine) took(turn *lockTurn) {
	l.mu.Lock()
	defer l.mu.Unlock()

	turn.held = time.Now()
	turn.patient = turn.held.Sub(turn.arrived) >= lockPatience
	l.turns = slices.DeleteFunc(l.turns, func(t *lockTurn) bool { return t == turn })
	l.holding = turn
	l.wake()
}

// leave takes turn out of the line, whether it held the lock or gave up.
func (l *lockLine) leave(turn *lockTurn) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.holding == turn {
		l.holding, l.still = nil, time.Now()
	}
	l.turns = slices.DeleteFunc(l.turns, func(t *lockTurn) bool { return t == turn })
	l.wake()
}

// wake has every waiter look at the line again. Called with mu held.
func (l *lockLine) wake() {
	if l.changed != nil {
		close(l.changed)
	}
	l.changed = make(chan struct{})
}

// mayAsk reports whether turn asks Ceph for the lock now, and otherwise what is closed
// when the line changes.
func (l *lockLine) mayAsk(turn *lockTurn) (bool, <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.holding != nil {
		return false, l.changed
	}

	now := time.Now()
	class := func(t *lockTurn) lockClass {
		if now.Sub(t.arrived) >= lockPatience {
			return lockPastPatience
		}

		return t.class
	}
	if now.Sub(l.still) >= lockAskAlone && class(turn) != lockForUpkeep {
		return true, nil
	}
	first := slices.MinFunc(l.turns, func(a, b *lockTurn) int {
		return cmp.Or(cmp.Compare(class(a), class(b)), a.arrived.Compare(b.arrived))
	})

	return first == turn, l.changed
}

// wait blocks until turn may ask Ceph for the lock, calling slow once if late elapses
// first.
func (l *lockLine) wait(ctx context.Context, turn *lockTurn, late <-chan time.Time, slow func()) error {
	recheck := time.NewTicker(lockLineRecheck)
	defer recheck.Stop()

	for {
		// ONE WHOSE TIME IS UP ASKS NOTHING: a lock command it cannot finish has to be undone.
		if err := ctx.Err(); err != nil {
			return err
		}

		ask, changed := l.mayAsk(turn)
		if ask {
			return nil
		}

		select {
		case <-changed:
		case <-recheck.C:
		case <-ctx.Done():
			return ctx.Err()
		case <-late:
			late = nil
			slow()
		}
	}
}

// yields reports whether upkeep that has the lock lets it go early: a job's operation
// waits. Upkeep that had itself waited lockPatience keeps its whole hold, or a busy day
// would leave eviction behind what jobs publish, unless that operation has waited as long:
// where jobs alone nearly fill the lock, whole holds would add up to a job's minute.
func (l *lockLine) yields() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.holding != nil && slices.ContainsFunc(l.turns, func(t *lockTurn) bool {
		return t.class != lockForUpkeep && (!l.holding.patient || time.Since(t.arrived) >= lockPatience)
	})
}

// jobWaits reports whether a job's operation is in the line, or took the lock from it: one
// that waited out a sweep's hold has it by the time the sweep asks.
func (l *lockLine) jobWaits() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.holding != nil && l.holding.class != lockForUpkeep ||
		slices.ContainsFunc(l.turns, func(t *lockTurn) bool { return t.class != lockForUpkeep })
}

// doing is what this process is doing with the lock, "" where it does not have it.
func (l *lockLine) doing() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.holding == nil {
		return ""
	}

	return fmt.Sprintf("%s, for %s", l.holding.op, time.Since(l.holding.held).Round(time.Second))
}

// used records one hold, and logs every kind's since the last time once lockUseEvery has
// passed.
func (l *lockLine) used(log *slog.Logger, op string, waited, held time.Duration) {
	if over, uses := l.record(op, waited, held); uses != "" {
		log.Info("what the cache index lock was held for", "over", over.Round(time.Second), "uses", uses)
	}
}

func (l *lockLine) record(op string, waited, held time.Duration) (time.Duration, string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	if l.stats == nil {
		l.stats, l.since = make(map[string]*lockUse), now
	}
	use := l.stats[op]
	if use == nil {
		use = &lockUse{}
		l.stats[op] = use
	}
	use.holds++
	use.held += held
	use.longestHeld, use.longestWaited = max(use.longestHeld, held), max(use.longestWaited, waited)

	over := now.Sub(l.since)
	if over < lockUseEvery {
		return 0, ""
	}
	var said []string
	for _, op := range slices.Sorted(maps.Keys(l.stats)) {
		use := l.stats[op]
		said = append(said, fmt.Sprintf("%s: %d held %s, longest %s, longest wait %s", op, use.holds,
			use.held.Round(10*time.Millisecond), use.longestHeld.Round(10*time.Millisecond),
			use.longestWaited.Round(10*time.Millisecond)))
	}
	l.stats, l.since = nil, time.Time{}

	return over, strings.Join(said, "; ")
}

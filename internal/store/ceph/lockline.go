package ceph

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// lockLine is this process's own line for the cache index lock: whoever is at its head
// asks Ceph for the lock, and everyone else waits here.
//
// THE LOCK ITSELF HAS NO ORDER. Every waiter asked again each cacheLockRetryDelay and
// whoever asked at the right moment had it, so an eviction pass that let it go every few
// seconds took it back ahead of the clones jobs waited on: 51 waits past 15 seconds in
// ten minutes, every holder this same process (the reference deployment, 2026-12-24). A
// waiter on another node is still seen only by the gap eviction leaves.
type lockLine struct {
	mu      sync.Mutex
	head    *lockTurn
	waiting []*lockTurn
	stats   map[string]*lockUse
	since   time.Time
}

// lockTurn is one operation's place in the line.
type lockTurn struct {
	op      string
	class   lockClass
	arrived time.Time
	// began is when it last came to the head.
	began time.Time
	ready chan struct{}
}

// lockClass orders the line, the lowest first.
type lockClass int

const (
	// lockForClone is what a job is waiting for before it goes on.
	lockForClone lockClass = iota
	lockForJob
	// lockForUpkeep is eviction, its sweeps and the index's own bookkeeping.
	lockForUpkeep
)

// lockPatience is how long a turn waits by its class. Past it a turn goes by when it
// arrived, ahead of every one that has waited less, so nothing starves: upkeep that never
// ran would let the pool fill, which costs every job its cache.
const lockPatience = 10 * time.Second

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

	turn := &lockTurn{op: op, class: class, arrived: time.Now(), ready: make(chan struct{})}
	l.waiting = append(l.waiting, turn)
	l.advance()

	return turn
}

// leave takes turn out of the line, wherever it is in it.
func (l *lockLine) leave(turn *lockTurn) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.head == turn {
		l.head = nil
	}
	l.waiting = slices.DeleteFunc(l.waiting, func(t *lockTurn) bool { return t == turn })
	l.advance()
}

// cede puts the head back in the line where it arrived, for one that found the lock held
// elsewhere: a turn that goes before it need not wait behind it for that holder.
func (l *lockLine) cede(turn *lockTurn) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.head != turn {
		return
	}
	l.head = nil
	turn.ready = make(chan struct{})
	l.waiting = append(l.waiting, turn)
	l.advance()
}

// advance brings the next turn to an empty head. Called with mu held.
func (l *lockLine) advance() {
	if l.head != nil || len(l.waiting) == 0 {
		return
	}

	now := time.Now()
	class := func(t *lockTurn) lockClass {
		if now.Sub(t.arrived) >= lockPatience {
			return -1
		}

		return t.class
	}
	next := slices.MinFunc(l.waiting, func(a, b *lockTurn) int {
		if by := int(class(a)) - int(class(b)); by != 0 {
			return by
		}

		return a.arrived.Compare(b.arrived)
	})
	l.waiting = slices.DeleteFunc(l.waiting, func(t *lockTurn) bool { return t == next })
	next.began = now
	l.head = next
	close(next.ready)
}

// wait blocks until turn is at the head, calling slow once if late elapses first.
func (l *lockLine) wait(ctx context.Context, turn *lockTurn, late <-chan time.Time, slow func()) error {
	l.mu.Lock()
	ready := turn.ready
	l.mu.Unlock()

	for {
		select {
		case <-ready:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-late:
			late = nil
			slow()
		}
	}
}

// jobWaits reports whether anything but upkeep is waiting.
func (l *lockLine) jobWaits() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.ContainsFunc(l.waiting, func(t *lockTurn) bool { return t.class != lockForUpkeep })
}

// doing is what this process's head is doing, "" where nothing is at it.
func (l *lockLine) doing() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.head == nil {
		return ""
	}

	return fmt.Sprintf("%s, for %s", l.head.op, time.Since(l.head.began).Round(time.Second))
}

// used records one hold, and logs every kind's since the last time once lockUseEvery has
// passed.
func (l *lockLine) used(log *slog.Logger, op string, waited, held time.Duration) {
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
		return
	}
	var said []string
	for _, op := range slices.Sorted(maps.Keys(l.stats)) {
		use := l.stats[op]
		said = append(said, fmt.Sprintf("%s: %d held %s, longest %s, longest wait %s", op, use.holds,
			use.held.Round(10*time.Millisecond), use.longestHeld.Round(10*time.Millisecond),
			use.longestWaited.Round(10*time.Millisecond)))
	}
	log.Info("what the cache index lock was held for", "over", over.Round(time.Second),
		"uses", strings.Join(said, "; "))
	l.stats, l.since = nil, time.Time{}
}

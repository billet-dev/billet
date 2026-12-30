package nodeclient

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	// ownListTime is how long the node's own sweep lets its host list what runs there (#2762). What the control plane
	// asks for keeps the runtime's own limit, since its caller waits for the answer.
	ownListTime = 10 * time.Minute
	// listPatience is how long a list has whatever waits for it, and how long anything waits for one that has taken longer
	// before it is given up. A list changes nothing, so the next sweep loses nothing by asking anew; what waits for it is
	// a destroy, a session's start or the loop itself.
	listPatience = 2 * time.Minute
	// givenUpInARow is how many of the node's own lists may be given up one after the other. The next has its whole time
	// whatever waits: a host with slow lists that is always tearing something down would never finish a sweep, and nobody
	// would ever find what it lost sight of. A job that ends late is better.
	givenUpInARow = 2
	// wholeListsApart is how long after one list that had its whole time the next may, where no job starts while the host
	// lists: new jobs wait for such a list too.
	wholeListsApart = time.Hour
)

// errTurnStopped is a sweep whose list came in as the operator's second signal did: it changes nothing.
var errTurnStopped = errors.New("this node is stopping, so the sweep changed nothing")

// wholeLists is when the last list that had its whole time ended. EVERY SERVE'S, so that a new registration brings none
// forward.
type wholeLists struct {
	// apart is how long the next waits after it; zero for no time.
	apart time.Duration

	mu    sync.Mutex
	ended time.Time
}

func (w *wholeLists) due() bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.ended.IsZero() || time.Since(w.ended) >= w.apart
}

func (w *wholeLists) oneEnded() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.ended = time.Now()
}

// lists is the one list of the host this serve has under way, and what waits for it.
//
// ONE AT A TIME: every sweep runs in the destroys' line.
type lists struct {
	patience time.Duration
	wholes   *wholeLists

	mu sync.Mutex
	// giveUp closes to give up the list under way, nil while there is none, and givenUp that it has.
	giveUp  chan struct{}
	givenUp bool
	// slow says that the list under way has taken longer than patience.
	slow bool
	// whole says that the list under way has its whole time, and inARow how many of the node's own before it were given up.
	whole  bool
	inARow int
	// impatient is how many have waited longer than patience: while any has, no slow list goes on but
	// a whole one.
	impatient int
	// over says that this serve is ending, so no list goes on or begins.
	over bool
	// told is what to run once a list is slow.
	told map[*func()]struct{}
}

func newLists(patience time.Duration, wholes *wholeLists) *lists {
	return &lists{patience: patience, wholes: wholes, told: map[*func()]struct{}{}}
}

// listTurn is one list under way.
type listTurn struct {
	// giveUp closes once the list is to be given up.
	giveUp <-chan struct{}
	// ended is to be called, as often as one likes, once it has ended, and came instead where it answered: ONE THAT
	// ANSWERED WAS NOT GIVEN UP, though something asked for that as its answer came.
	ended, came func()
	// whole says that it is given up for nothing that waits, but only as this serve ends.
	whole bool
}

// begin is a list about to be asked for. own says it is the node's own: ONLY THOSE COUNT, since one the control plane asks
// for has no more than two minutes and says nothing of whether a longer one would have ended.
func (l *lists) begin(own bool) listTurn {
	l.mu.Lock()
	defer l.mu.Unlock()

	mine := make(chan struct{})
	l.giveUp, l.givenUp, l.slow = mine, false, false
	l.whole = own && l.inARow >= givenUpInARow && l.wholes.due()

	if l.over {
		l.giveUpLocked()
	}

	slow := time.AfterFunc(l.patience, func() { l.becameSlow(mine) })

	end := func(came bool) {
		slow.Stop()

		l.mu.Lock()
		defer l.mu.Unlock()

		if l.giveUp != mine {
			return
		}

		switch {
		case !own:
		case l.givenUp && !came:
			l.inARow++
		default:
			l.inARow = 0
		}

		if l.whole {
			l.wholes.oneEnded()
		}

		l.giveUp, l.slow, l.whole = nil, false, false
	}

	return listTurn{
		giveUp: mine, whole: l.whole,
		ended: func() { end(false) }, came: func() { end(true) },
	}
}

// giveUpLocked gives up the list under way if this serve is ending, or if the list is slow and something has waited too
// long, but for a whole one. NEVER ONE THAT IS NOT SLOW: a destroy may have waited behind others for longer than patience before the list
// began, and a node that is always tearing down would never sweep. The caller holds l.mu.
func (l *lists) giveUpLocked() {
	if l.giveUp != nil && !l.givenUp && (l.over || l.slow && !l.whole && l.impatient > 0) {
		l.givenUp = true
		close(l.giveUp)
	}
}

func (l *lists) becameSlow(list chan struct{}) {
	l.mu.Lock()

	var tell []func()

	if l.giveUp == list {
		l.slow = true
		l.giveUpLocked()

		for f := range l.told {
			tell = append(tell, *f)
		}

		clear(l.told)
	}
	l.mu.Unlock()

	for _, f := range tell {
		f()
	}
}

// onSlow runs f once a list has been under way for longer than patience, now if one has. The caller calls what it
// answers once f is not wanted any more; f may still be running then.
func (l *lists) onSlow(f func()) func() {
	l.mu.Lock()

	if l.slow {
		l.mu.Unlock()
		f()

		return func() {}
	}

	key := &f
	l.told[key] = struct{}{}
	l.mu.Unlock()

	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()

		delete(l.told, key)
	}
}

// waits is something that waits for whatever list is under way. Past patience a slow list is given up unless it is whole,
// and so is any other that becomes slow before the caller calls what this answers, which it may do more than once.
func (l *lists) waits() func() {
	var ended, counted bool

	timer := time.AfterFunc(l.patience, func() {
		l.mu.Lock()
		defer l.mu.Unlock()

		if ended {
			return
		}

		counted = true
		l.impatient++
		l.giveUpLocked()
	})

	return func() {
		timer.Stop()

		l.mu.Lock()
		defer l.mu.Unlock()

		if counted && !ended {
			l.impatient--
		}

		ended = true
	}
}

// stop gives up the list under way and every later one: this serve is ending.
func (l *lists) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.over = true
	l.giveUpLocked()
}

func (l *lists) stopped() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.over
}

// sweptBy is compute whose sweep is sweep: the control plane's, run as the node's own is.
type sweptBy struct {
	Compute

	sweep func(ctx context.Context) error
}

func (s sweptBy) Sweep(ctx context.Context) error { return s.sweep(ctx) }

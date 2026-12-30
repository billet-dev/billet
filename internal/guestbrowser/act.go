package guestbrowser

import (
	"sync"
	"sync/atomic"
	"time"
)

// actWriteBound bounds the write of what a viewer does: a change of who holds the input waits for one
// under way. One cut short ends the connection to Chrome, as any does.
const actWriteBound = 250 * time.Millisecond

// act is a viewer's leave to act on a page, apart from its connection: one whose input was given to
// another goes on watching.
//
// IT ENDS IN TWO STEPS. stop refuses whatever has not yet begun to be written, and waits for nothing, so
// whoever finds a viewer over says so at once, whatever locks it holds. settle then waits for the one
// write that had begun: after it, nothing of the viewer's is written.
type act struct {
	over atomic.Bool
	// mu is held over the check and the write of what is done under it, never over a reply.
	mu sync.Mutex
	// gone is closed as it stops, or nil where nothing waits for that.
	gone chan struct{}
	once sync.Once
}

func (a *act) stop() {
	a.over.Store(true)

	if a.gone != nil {
		a.once.Do(func() { close(a.gone) })
	}
}

// settle is never called with the hub's lock held, which a write's check takes.
func (a *act) settle() {
	a.mu.Lock()
	a.mu.Unlock() //nolint:gocritic,staticcheck // nothing is done under it: having had it is the wait
}

// commit is what a command is written under, all in the writer's turn: by is whose doing it is, or nil
// for the engine's own; still is asked last before the write; and done is told, before by is let go,
// whether the whole command was written. A nil commit holds always.
type commit struct {
	by    *act
	still func() bool
	done  func(whole bool)
}

// while is a commit of the engine's own that holds while still does.
func while(still func() bool) *commit { return &commit{still: still} }

// begin says whether the command is to be written now; one that is has its end called.
func (w *commit) begin() bool {
	if w == nil {
		return true
	}

	if w.by != nil {
		w.by.mu.Lock()
	}

	if w.by != nil && w.by.over.Load() || w.still != nil && !w.still() {
		if w.by != nil {
			w.by.mu.Unlock()
		}

		return false
	}

	return true
}

// end says how the write went.
func (w *commit) end(whole bool) {
	if w == nil {
		return
	}

	if w.done != nil {
		w.done(whole)
	}

	if w.by != nil {
		w.by.mu.Unlock()
	}
}

// bound is how long the write may take, or 0 for the call's own bound alone.
func (w *commit) bound() time.Duration {
	if w == nil || w.by == nil {
		return 0
	}

	return actWriteBound
}

package api

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/webauth"
)

// windowRead is one read of a window, every repository's, never changed once read, since
// every caller counts from it at once. readAt is when it was read on the clock's own
// reading, which a step of the wall clock does not move.
type windowRead[T any] struct {
	value   T
	partial bool
	since   time.Time
	until   time.Time
	readAt  time.Time
}

// windowFetch reads [since, until), every repository's, and whether the window held more
// than one read takes. It reads nothing of ctx but its end: one read is shared by every
// caller, begun under whichever asked first.
type windowFetch[T any] func(ctx context.Context, since, until time.Time) (T, bool, error)

// sharedRead reads each window once for every caller, at most once a shared span: a read
// in flight is joined by every caller that asks for its window meanwhile; one that failed
// is kept by nobody, and one nobody asked for in kept is let go. At most cap(computing)
// requests count from a read at once, and people bounds how often one person asks.
type sharedRead[T any] struct {
	now       func() time.Time
	shared    time.Duration
	kept      time.Duration
	budget    time.Duration
	mu        sync.Mutex
	held      map[string]windowRead[T]
	flying    map[string]*readCall[T]
	people    perPerson
	computing chan struct{}
}

// readCall is one read in flight: done is closed once read or err is set.
type readCall[T any] struct {
	done chan struct{}
	read windowRead[T]
	err  error
}

func newSharedRead[T any](now func() time.Time, shared, kept time.Duration, perMinute, computing int,
	budget time.Duration,
) *sharedRead[T] {
	return &sharedRead[T]{now: now, shared: shared, kept: kept, budget: budget,
		held: map[string]windowRead[T]{}, flying: map[string]*readCall[T]{},
		people:    perPerson{now: now, span: time.Minute, limit: perMinute},
		computing: make(chan struct{}, computing)}
}

// fresh answers window's read while it is younger than the shared span, letting go of every
// read that is past kept; an age below zero is a clock that went back, and is not fresh.
// Called with mu held.
func (s *sharedRead[T]) fresh(window string) (windowRead[T], bool) {
	now := s.now()
	for k, r := range s.held {
		if age := now.Sub(r.readAt); age < 0 || age >= s.kept {
			delete(s.held, k)
		}
	}

	r, ok := s.held[window]
	if !ok || now.Sub(r.readAt) >= s.shared {
		return windowRead[T]{}, false
	}

	return r, true
}

// errReadPanic is a read that panicked, answered as could-not-tell.
var errReadPanic = errors.New("api: a shared read panicked")

// read is window's read: from the shared span, the one in flight, or one begun now. All
// three are decided under one lock, so a caller never begins a second read beside one that
// is in flight or was just kept. A caller leaves at its own context; the read runs under a
// bound of its own, never one caller's, so one that gives up fails nobody else.
func (s *sharedRead[T]) read(ctx context.Context, window string, span time.Duration, fetch windowFetch[T]) (windowRead[T], error) {
	return s.readBack(ctx, window, span, 0, fetch)
}

// readBack reads a window that ends back before the moment it is read: the window
// before a window, for one, whose key must be its own.
func (s *sharedRead[T]) readBack(ctx context.Context, window string, span, back time.Duration,
	fetch windowFetch[T],
) (windowRead[T], error) {
	s.mu.Lock()
	if r, ok := s.fresh(window); ok {
		s.mu.Unlock()

		return r, nil
	}

	c, flying := s.flying[window]
	if !flying {
		c = &readCall[T]{done: make(chan struct{})}
		s.flying[window] = c

		// NOT ENDED BY THE CALLER THAT BEGAN IT: the read is every caller's, and ends at its own
		// bound. A fetch reads nothing of a context but its end, so the values the beginning
		// caller's context carries (its grant among them) decide nothing of it.
		go s.run(context.WithoutCancel(ctx), c, window, span, back, fetch)
	}
	s.mu.Unlock()

	select {
	case <-ctx.Done():
		return windowRead[T]{}, ctx.Err()
	case <-c.done:
		return c.read, c.err
	}
}

// run makes one read for c, keeps it when it succeeded, and then tells every caller waiting
// on it. A panic in the read is recovered here, and answered as could-not-tell: nothing
// above this goroutine would recover it.
func (s *sharedRead[T]) run(ctx context.Context, c *readCall[T], window string, span, back time.Duration,
	fetch windowFetch[T],
) {
	defer func() {
		if p := recover(); p != nil {
			c.read, c.err = windowRead[T]{}, errReadPanic
		}

		s.mu.Lock()
		delete(s.flying, window)
		if c.err == nil {
			s.held[window] = c.read
			// LET GO OF IT ONCE NOBODY CAN BE SERVED IT, whether or not anybody asks again: an
			// idle dashboard must not keep a window's rows in the controller.
			readAt := c.read.readAt
			time.AfterFunc(s.kept, func() {
				s.mu.Lock()
				defer s.mu.Unlock()

				if r, ok := s.held[window]; ok && r.readAt.Equal(readAt) {
					delete(s.held, window)
				}
			})
		}
		s.mu.Unlock()

		close(c.done)
	}()

	ctx, cancel := context.WithTimeout(ctx, s.budget)
	defer cancel()

	readAt := s.now()
	until := readAt.UTC().Add(-back)
	since := until.Add(-span)

	value, partial, err := fetch(ctx, since, until)
	if err != nil {
		c.err = err

		return
	}

	c.read = windowRead[T]{value: value, partial: partial, since: since, until: until, readAt: readAt}
}

// ownRead is read as a caller may be told it: read itself while it holds the whole window, and
// otherwise, the shared read having been cut by how many jobs every repository's window held,
// the caller's own jobs read again to the same bound by fetch. Whether the answer is partial
// is then whether their own jobs passed the bound, never whether another's did: another's job
// is a job that does not exist (ADR-035).
//
// THE READ AGAIN TAKES ONE OF gate'S PLACES, the computing a shared read's callers share, so a
// cut window read again by many people at once is a few reads at a time.
func ownRead[T any](ctx context.Context, g *webauth.Grant, read windowRead[T], gate chan struct{},
	fetch func(ctx context.Context, from, until time.Time, scope alloc.ReadScope) (T, bool, error),
) (windowRead[T], error) {
	if !read.partial {
		return read, nil
	}
	select {
	case gate <- struct{}{}:
	case <-ctx.Done():
		return windowRead[T]{}, ctx.Err()
	}
	defer func() { <-gate }()
	value, partial, err := fetch(ctx, read.since, read.until, readScopeOf(g.Scope()))
	if err != nil {
		return windowRead[T]{}, err
	}

	return windowRead[T]{value: value, partial: partial, since: read.since, until: read.until, readAt: read.readAt}, nil
}

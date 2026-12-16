package app

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	// cdpCloseWorkers is how many of the edge's CDP streams' close-time use records are written at
	// once (#1171): a ledger that ignores its context holds at most these, never one per close.
	cdpCloseWorkers = 4
	// cdpClosesPending bounds the sessions whose close-time use waits to be written. One past it is
	// dropped and logged, which costs at most an idle timeout run from the session's last recheck's
	// record, every cdpRecheck, rather than from its close.
	cdpClosesPending = 1024
)

// cdpCloses writes CDP streams' close-time use (#1171): per session, the newest close not yet
// written, merged as closes come; written by a fixed set of workers under the edge's life, started
// with the first close; and at most a bound of sessions pending. A close past the bound is dropped,
// logged once each time the writer begins to drop. A ledger that never answers holds every worker
// for good, and then every close is dropped for the edge's life: each session's idle timeout runs
// from its rechecks' records alone, never from its close.
type cdpCloses struct {
	write   func(ctx context.Context, id string, at time.Time)
	log     *slog.Logger
	workers int
	bound   int

	mu      sync.Mutex
	pending map[string]time.Time
	queue   []string
	started bool
	// dropping is whether the last close it was asked to record was dropped.
	dropping bool
	wake     chan struct{}
}

// newCDPCloses is a writer of close-time use through write, with this file's bounds.
func newCDPCloses(write func(ctx context.Context, id string, at time.Time), log *slog.Logger) *cdpCloses {
	return &cdpCloses{write: write, log: log, workers: cdpCloseWorkers, bound: cdpClosesPending,
		pending: map[string]time.Time{}, wake: make(chan struct{}, cdpCloseWorkers)}
}

// record asks that session id's use at at be written, under base: merged into one pending for the
// session, the newest kept; dropped past the bound, and nothing once base has ended, since no
// worker writes it then.
func (w *cdpCloses) record(base context.Context, id string, at time.Time) {
	if base.Err() != nil {
		return
	}

	w.mu.Lock()

	if prev, ok := w.pending[id]; ok {
		if at.After(prev) {
			w.pending[id] = at
		}

		w.mu.Unlock()

		return
	}

	if len(w.pending) >= w.bound {
		began := !w.dropping
		w.dropping = true
		w.mu.Unlock()

		if began {
			w.log.Warn("browser sessions' use at their streams' close is not being recorded: too many wait to "+
				"be; their idle timeouts run from their rechecks' records", "session", id)
		}

		return
	}

	w.dropping = false
	w.pending[id] = at
	w.queue = append(w.queue, id)

	if !w.started {
		w.started = true

		for range w.workers {
			go w.work(base)
		}
	}

	w.mu.Unlock()

	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// take is the oldest session pending and its newest close, if any.
func (w *cdpCloses) take() (string, time.Time, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if len(w.queue) == 0 {
		return "", time.Time{}, false
	}

	id := w.queue[0]
	w.queue = w.queue[1:]
	at := w.pending[id]
	delete(w.pending, id)

	return id, at, true
}

// work writes what is pending until base ends.
func (w *cdpCloses) work(base context.Context) {
	for {
		if id, at, ok := w.take(); ok {
			w.write(base, id, at)

			continue
		}

		select {
		case <-base.Done():
			return
		case <-w.wake:
		}
	}
}

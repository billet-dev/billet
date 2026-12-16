package app

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// heldWrites is a ledger's activity write that holds until released, whatever its context
// says, and counts what it was asked and what it held at once.
type heldWrites struct {
	mu      sync.Mutex
	release chan struct{}
	started chan string
	held    int
	most    int
	written map[string][]time.Time
}

func newHeldWrites() *heldWrites {
	return &heldWrites{release: make(chan struct{}), started: make(chan string, 64),
		written: map[string][]time.Time{}}
}

func (h *heldWrites) write(_ context.Context, id string, at time.Time) {
	h.mu.Lock()
	h.held++
	h.most = max(h.most, h.held)
	h.mu.Unlock()

	h.started <- id

	<-h.release

	h.mu.Lock()
	h.held--
	h.written[id] = append(h.written[id], at)
	h.mu.Unlock()
}

// A CDP STREAM'S CLOSE-TIME USE IS WRITTEN BY A BOUNDED WRITER (#1171): against a ledger
// that never answers, however many streams close, no more writes wait on it than the
// writer's workers, no more sessions wait to be written than its bound, a close past the
// bound is dropped, and a session's closes while it waits are one write of the newest.
func TestCloseTimeUseIsWrittenByABoundedWriter(t *testing.T) {
	t.Parallel()

	synctest.Test(t, closeTimeUseIsWrittenByABoundedWriter)
}

func closeTimeUseIsWrittenByABoundedWriter(t *testing.T) {
	h := newHeldWrites()
	w := newCDPCloses(h.write, slog.New(slog.DiscardHandler))
	w.workers, w.bound = 2, 3

	base, stop := context.WithCancel(t.Context())
	defer stop()

	at := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	// Two sessions taken by the two workers, each held by the ledger.
	w.record(base, "s1", at)
	w.record(base, "s2", at)

	taken := map[string]bool{<-h.started: true, <-h.started: true}
	if !taken["s1"] || !taken["s2"] {
		t.Fatalf("the workers took %v, want s1 and s2", taken)
	}

	// Three more wait, the bound; s3 closes again later and earlier, kept as its newest; s6
	// is past the bound and dropped.
	w.record(base, "s3", at.Add(time.Second))
	w.record(base, "s4", at)
	w.record(base, "s5", at)
	w.record(base, "s3", at.Add(3*time.Second))
	w.record(base, "s3", at.Add(2*time.Second))
	w.record(base, "s6", at)

	// EVERY GOROUTINE THE WRITER STARTED HAS RUN: one that took what waits would hold it too.
	synctest.Wait()

	w.mu.Lock()
	pending := len(w.pending)
	w.mu.Unlock()

	if pending != 3 {
		t.Errorf("%d sessions wait to be written, want the bound's 3", pending)
	}

	close(h.release)

	for range 3 {
		<-h.started
	}

	// EVERY WORKER IDLE: each blocked on its wake or its base, nothing left to write.
	synctest.Wait()

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.most != 2 {
		t.Errorf("%d writes waited on the ledger at once, want the workers' 2", h.most)
	}

	for _, id := range []string{"s1", "s2", "s4", "s5"} {
		if got := h.written[id]; len(got) != 1 || !got[0].Equal(at) {
			t.Errorf("%s was written %v, want once at its close", id, got)
		}
	}

	if got := h.written["s3"]; len(got) != 1 || !got[0].Equal(at.Add(3*time.Second)) {
		t.Errorf("s3 was written %v, want once at its newest close", got)
	}

	if got, ok := h.written["s6"]; ok {
		t.Errorf("s6, past the bound, was written %v", got)
	}
}

// A WRITER WHOSE EDGE HAS ENDED takes no close, and one that drops warns once as it begins
// to, not once a close.
func TestAWriterDropsQuietly(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		logged := &countingHandler{wrote: make(chan struct{}, 8)}

		h := newHeldWrites()
		defer close(h.release)

		w := newCDPCloses(h.write, slog.New(logged))
		w.workers, w.bound = 1, 1

		base, stop := context.WithCancel(t.Context())

		w.record(base, "s1", time.Time{})
		<-h.started
		w.record(base, "s2", time.Time{})

		for _, id := range []string{"s3", "s4", "s5"} {
			w.record(base, id, time.Time{})
		}

		if n := len(logged.wrote); n != 1 {
			t.Errorf("three closes dropped in a row logged %d warnings, want 1", n)
		}

		stop()
		synctest.Wait()

		w.record(base, "s6", time.Time{})

		if n := len(logged.wrote); n != 1 {
			t.Errorf("a close after the edge ended logged; %d warnings, want 1", n)
		}

		// ONE WITH ROOM, ASKED AFTER ITS EDGE ENDED, takes nothing and starts nothing.
		ended := newCDPCloses(h.write, slog.New(logged))
		ended.bound = 1

		ended.record(base, "s7", time.Time{})
		ended.record(base, "s8", time.Time{})

		ended.mu.Lock()
		defer ended.mu.Unlock()

		if len(ended.pending) != 0 || ended.started || len(logged.wrote) != 1 {
			t.Errorf("a writer whose edge ended took %v, started %v and logged %d warnings, want nothing",
				ended.pending, ended.started, len(logged.wrote))
		}
	})
}

// A CLOSE AFTER A SESSION'S WRITE BEGAN is written again, after it: the newest close is
// never lost to a write already under way with an older one.
func TestACloseDuringItsSessionsWriteIsWrittenAfter(t *testing.T) {
	t.Parallel()

	synctest.Test(t, aCloseDuringItsSessionsWriteIsWrittenAfter)
}

func aCloseDuringItsSessionsWriteIsWrittenAfter(t *testing.T) {
	h := newHeldWrites()
	w := newCDPCloses(h.write, slog.New(slog.DiscardHandler))
	w.workers = 1

	at := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	base, stop := context.WithCancel(t.Context())
	defer stop()

	w.record(base, "s1", at)
	<-h.started

	w.record(base, "s1", at.Add(time.Second))
	close(h.release)
	<-h.started
	synctest.Wait()

	h.mu.Lock()
	defer h.mu.Unlock()

	if got := fmt.Sprint(h.written["s1"]); got != fmt.Sprint([]time.Time{at, at.Add(time.Second)}) {
		t.Errorf("s1 was written %s, want its first close and then its second", got)
	}
}

// A STREAM'S CLOSE RECORDS ITS USE THROUGH THE EDGE'S BOUNDED WRITER (#1171), never a
// goroutine of its own: the close is written, and by the writer the edge made for it.
func TestAStreamsCloseRecordsItsUseThroughTheWriter(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		base, stop := context.WithCancel(t.Context())
		defer stop()

		l := newCDPLedger()
		e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: base, every: cdpRecheck,
			log: slog.New(slog.DiscardHandler)}

		st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
		if refused != nil {
			t.Fatalf("OpenCDP: %v", refused)
		}

		// THE EDGE'S WRITER WRITES THROUGH A LEDGER THAT HOLDS, so what it was handed is seen.
		h := newHeldWrites()
		defer close(h.release)

		e.closesOnce.Do(func() { e.closes = newCDPCloses(h.write, e.log) })

		st.End()
		synctest.Wait()

		select {
		case id := <-h.started:
			if id != "s1" {
				t.Errorf("the writer was handed %s's close, want s1's", id)
			}
		default:
			t.Error("the stream's close was not recorded through the edge's writer")
		}

		l.edit(func(l *cdpLedgerFake) {
			if l.uses != 1 {
				t.Errorf("the ledger recorded %d uses beside the writer, want only the opening's", l.uses)
			}
		})
	})
}

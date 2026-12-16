package app

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

// EVERY STREAM'S WATCH CALLS THE LEDGER IN ONE BOUNDED SET OF SLOTS (#2176): against a ledger that
// ignores its context, however many streams are open, no more reads are held at once than the
// slots; a watch that finds no slot free in time counts its pass unread, so its stream ends at its
// expiry as one nobody can read; and a stream whose read is held ends all the same.
func TestTheWatchesCallTheLedgerInABoundedSet(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		base, stop := context.WithCancel(t.Context())
		defer stop()

		l := newCDPLedger()
		e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: base, every: cdpRecheck,
			log: slog.New(slog.DiscardHandler), watchBound: 2}

		var streams []func() bool

		var ends []func()

		defer func() {
			for _, end := range ends {
				end()
			}
		}()

		for range 5 {
			st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
			if refused != nil {
				t.Fatalf("OpenCDP: %v", refused)
			}

			ends = append(ends, st.End)
			streams = append(streams, func() bool { return st.Life.Err() != nil })
		}

		// A LEDGER THAT NEVER ANSWERS, let go as the test ends so the bubble's goroutines can.
		hang := make(chan struct{})
		l.edit(func(l *cdpLedgerFake) { l.hang = hang })

		defer close(hang)

		// PAST EVERY STREAM'S EXPIRY: three passes unread and a read's bound.
		time.Sleep(time.Duration(cdpUnreadPasses+1)*cdpRecheck + cdpLedgerWait)
		synctest.Wait()

		l.edit(func(l *cdpLedgerFake) {
			if l.mostHeld != 2 {
				t.Errorf("%d reads were held at once, want the watches' 2 slots", l.mostHeld)
			}
		})

		for i, ended := range streams {
			if !ended() {
				t.Errorf("stream %d is still open past its expiry with the ledger unanswering", i)
			}
		}
	})
}

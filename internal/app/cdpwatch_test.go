package app

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

// A WATCH'S SLOT IS FREE AGAIN ONCE ITS CALL RETURNS (#2176): one stream and one slot, its every
// recheck read and its use recorded, pass after pass, never a slot held by a call that returned.
func TestAWatchsSlotIsFreeAgainOnceItsCallReturns(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		base, stop := context.WithCancel(t.Context())
		defer stop()

		l := newCDPLedger()
		e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: base, every: cdpRecheck,
			log: slog.New(slog.DiscardHandler), watchBound: 1}

		st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
		if refused != nil {
			t.Fatalf("OpenCDP: %v", refused)
		}

		defer st.End()

		const passes = 5

		time.Sleep(passes*cdpRecheck + time.Second)
		synctest.Wait()

		l.edit(func(l *cdpLedgerFake) {
			if l.uses != 1+passes {
				t.Errorf("a stream open for %d rechecks with one slot recorded %d uses, want its opening's and %d",
					passes, l.uses, passes)
			}
		})

		if st.Life.Err() != nil {
			t.Error("a stream whose every recheck was read ended")
		}
	})
}

// A USE THAT NEVER ANSWERS LEAVES NO READ WITHOUT A SLOT (#2176): uses are recorded in slots of
// their own, so with every use slot held by a write that never returns, a stream's rechecks are
// still read and it stays open; the uses no slot was free for are said once, not every recheck.
func TestAHeldUseLeavesNoReadWithoutASlot(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		base, stop := context.WithCancel(t.Context())
		defer stop()

		logged := &countingHandler{wrote: make(chan struct{}, 8)}
		l := newCDPLedger()
		e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: base, every: cdpRecheck,
			log: slog.New(logged), watchBound: 1}

		st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
		if refused != nil {
			t.Fatalf("OpenCDP: %v", refused)
		}

		defer st.End()

		useHang := make(chan struct{})
		l.edit(func(l *cdpLedgerFake) { l.useHang = useHang })

		defer close(useHang)

		// PAST THE STREAM'S EXPIRY SEVERAL TIMES OVER.
		time.Sleep(time.Duration(2*cdpUnreadPasses+1)*cdpRecheck + cdpLedgerWait)
		synctest.Wait()

		if st.Life.Err() != nil {
			t.Error("a stream whose every recheck read its session running ended while its use was held")
		}

		if n := len(logged.wrote); n != 1 {
			t.Errorf("the uses dropped recheck after recheck were said %d times, want once", n)
		}
	})
}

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

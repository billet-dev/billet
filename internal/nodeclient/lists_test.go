package nodeclient

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func givenUp(list <-chan struct{}) bool {
	select {
	case <-list:
		return true
	default:
		return false
	}
}

// A LIST IS GIVEN UP ONCE SOMETHING HAS WAITED FOR IT ITS WHOLE PATIENCE, and never for what stopped waiting before.
func TestAListIsGivenUpOnlyForWhatHasWaitedLongEnough(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		l := newLists(time.Minute, &wholeLists{})
		first := l.begin(true)
		list, ended := first.giveUp, first.ended

		for range 3 {
			done := l.waits()
			time.Sleep(59 * time.Second)
			done()
			done()
		}

		time.Sleep(time.Hour)

		if givenUp(list) {
			t.Fatal("a list was given up for what no longer waits")
		}

		done := l.waits()
		time.Sleep(time.Minute)
		synctest.Wait()

		if !givenUp(list) {
			t.Fatal("a list goes on past the patience of what waits for it")
		}

		ended()

		// THE NEXT HAS ITS TIME ALL THE SAME, or a node always tearing down would never sweep, and no more than that.
		second := l.begin(true)
		next, ended := second.giveUp, second.ended
		time.Sleep(59 * time.Second)

		if givenUp(next) {
			t.Error("a list was given up before its time for what had waited behind something else")
		}

		time.Sleep(time.Second)
		synctest.Wait()

		if !givenUp(next) {
			t.Error("a slow list goes on though something has waited too long")
		}

		ended()
		done()
		done()

		third := l.begin(false)
		last := third.giveUp
		defer third.ended()

		time.Sleep(time.Hour)

		if givenUp(last) {
			t.Error("a list was given up though nothing waits any more")
		}

		// WHAT WAITS NOW COUNTS, however often what waited before said that it does no more.
		defer l.waits()()
		time.Sleep(time.Minute)
		synctest.Wait()

		if !givenUp(last) {
			t.Error("a list goes on past the patience of what began to wait since")
		}

		third.ended()

		last = l.begin(true).giveUp
		l.stop()

		if !givenUp(last) || !l.stopped() {
			t.Error("a list goes on though its loop ends")
		}

		if !givenUp(l.begin(true).giveUp) {
			t.Error("a list began though its loop ends")
		}
	})
}

// WHAT IS TOLD OF A SLOW LIST is told once, of that list alone.
func TestASlowListIsToldOf(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		l := newLists(time.Minute, &wholeLists{})

		var told, dropped atomic.Int64

		l.onSlow(func() { told.Add(1) })
		l.onSlow(func() { dropped.Add(1) })()

		ended := l.begin(true).ended
		time.Sleep(30 * time.Second)
		ended()

		// THE LAST ONE'S TIME PASSES while this is under way.
		ended = l.begin(true).ended
		time.Sleep(59 * time.Second)
		synctest.Wait()

		if told.Load() != 0 {
			t.Fatal("a list that has not run its time was called slow")
		}

		time.Sleep(time.Second)
		synctest.Wait()

		if told.Load() != 1 || dropped.Load() != 0 {
			t.Errorf("told %d times and %d after it was dropped, want once and never", told.Load(), dropped.Load())
		}

		l.onSlow(func() { told.Add(1) })

		if told.Load() != 2 {
			t.Error("a slow list was not told of at once")
		}

		ended()
		l.onSlow(func() { told.Add(1) })

		if told.Load() != 2 {
			t.Error("a list that has ended was called slow")
		}
	})
}

// AFTER TWO OF THE NODE'S OWN IN A ROW WERE GIVEN UP THE NEXT HAS ITS WHOLE TIME, whatever waits, but for the end of its
// loop. The control plane's neither count nor end the count.
func TestTheListAfterTwoGivenUpHasItsWholeTime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		l := newLists(time.Minute, &wholeLists{})
		defer l.waits()()

		// list runs one for five minutes and answers whether it was given up, and whether it was said to be whole.
		list := func(own bool) (bool, bool) {
			turn := l.begin(own)
			defer turn.ended()

			time.Sleep(5 * time.Minute)
			synctest.Wait()

			up := givenUp(turn.giveUp)

			// AS OFTEN AS ONE LIKES, and counted once.
			turn.ended()
			turn.came()

			return up, turn.whole
		}

		for round := range 2 {
			for i, want := range []struct{ own, givenUp, whole bool }{
				{own: true, givenUp: true},
				{own: false, givenUp: true},
				{own: true, givenUp: true},
				{own: false, givenUp: true},
				{own: true, whole: true},
			} {
				if up, whole := list(want.own); up != want.givenUp || whole != want.whole {
					t.Errorf("round %d, list %d: given up %v and whole %v, want %+v", round, i, up, whole, want)
				}
			}
		}

		// ONE THAT ENDED BY ITSELF ENDS THE COUNT.
		list(true)

		quick := l.begin(true)
		quick.ended()
		quick.ended()
		list(true)

		if up, whole := list(true); !up || whole {
			t.Errorf("given up %v and whole %v after one alone was given up, want it given up", up, whole)
		}

		whole := l.begin(true)
		defer whole.ended()

		if !whole.whole {
			t.Fatal("the list after two given up has not its whole time")
		}

		l.stop()

		if !givenUp(whole.giveUp) {
			t.Error("a whole list goes on though its loop ends")
		}
	})
}

// A LIST IS GIVEN UP ONLY ONCE IT IS SLOW ITSELF, though what waits for it waited behind something else before, and ONE
// THAT ANSWERED COUNTS AS NONE GIVEN UP, though something gave it up as its answer came.
func TestAListIsGivenUpOnlyOnceSlowAndCountsOnlyWithoutAnAnswer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		l := newLists(time.Minute, &wholeLists{})
		defer l.waits()()

		time.Sleep(30 * time.Second)

		// list runs one that answers or does not, once it was given up.
		list := func(answers bool) bool {
			turn := l.begin(true)
			defer turn.ended()

			time.Sleep(59 * time.Second)
			synctest.Wait()

			if givenUp(turn.giveUp) {
				t.Error("a list was given up before it was slow")
			}

			time.Sleep(2 * time.Second)
			synctest.Wait()

			if givenUp(turn.giveUp) == turn.whole {
				t.Errorf("a slow list whose whole time is %v was not treated so", turn.whole)
			}

			if answers {
				turn.came()
			}

			return turn.whole
		}

		for i, tc := range []struct{ answers, whole bool }{{}, {answers: true}, {}, {}, {whole: true}} {
			if whole := list(tc.answers); whole != tc.whole {
				t.Errorf("list %d has its whole time %v, want %v", i, whole, tc.whole)
			}
		}
	})
}

// WHERE NO JOB STARTS WHILE THE HOST LISTS, a list has its whole time once an hour at most, whichever serve asks for it.
// Between two such lists every one is given up for what waits.
func TestWholeListsKeepTheirDistance(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		wholes := &wholeLists{apart: time.Hour}

		l := newLists(time.Minute, wholes)
		waited := l.waits()

		list := func() bool {
			turn := l.begin(true)
			defer turn.ended()

			time.Sleep(5 * time.Minute)
			synctest.Wait()

			if up := givenUp(turn.giveUp); up == turn.whole {
				t.Errorf("a list said to be whole %v was given up %v", turn.whole, up)
			}

			return turn.whole
		}

		for i, want := range []bool{false, false, true, false, false, false} {
			if whole := list(); whole != want {
				t.Fatalf("list %d has its whole time %v, want %v", i, whole, want)
			}
		}

		waited()

		// A NEW REGISTRATION, fifteen minutes on.
		l = newLists(time.Minute, wholes)
		defer l.waits()()

		// THE HOUR COUNTS FROM THE END of the last: nine lists of five minutes, and the next begins as it is over.
		for i := range 9 {
			if list() {
				t.Fatalf("list %d after the new registration has its whole time within the hour", i)
			}
		}

		if !list() {
			t.Error("no list has its whole time once the hour is over")
		}
	})
}

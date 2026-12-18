package workspacectl

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A KICK IS A PASS NOW (#2279): the controller's loop passes at once, then at a kick without its
// clock moving, at most once more for kicks that came during a pass, and at its ticks still; a nil
// Kick wakes nothing and never fires.
func TestAKickIsAPassNow(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		kick := NewKick()
		hold := make(chan struct{})

		var count atomic.Int32

		done := make(chan struct{})

		go func() {
			defer close(done)

			passes(ctx, 5*time.Second, kick.woken(), func() {
				if count.Add(1) == 2 {
					<-hold
				}
			})
		}()

		synctest.Wait()

		if n := count.Load(); n != 1 {
			t.Fatalf("%d passes at the start, want 1", n)
		}

		began := time.Now()

		// A KICK: a pass now, the clock not moved.
		kick.Wake()
		synctest.Wait()

		if n := count.Load(); n != 2 || time.Since(began) != 0 {
			t.Fatalf("%d passes %v after a kick, want 2 at once", count.Load(), time.Since(began))
		}

		// KICKS DURING A PASS are one pass after it.
		kick.Wake()
		kick.Wake()
		kick.Wake()
		close(hold)
		synctest.Wait()

		if n := count.Load(); n != 3 || time.Since(began) != 0 {
			t.Fatalf("%d passes after three kicks during one, want 3 at once", n)
		}

		// AND ITS TICKS STILL.
		time.Sleep(5 * time.Second)
		synctest.Wait()

		if n := count.Load(); n != 4 {
			t.Fatalf("%d passes after a tick, want 4", n)
		}

		cancel()
		<-done
	})

	var none *Kick
	none.Wake()

	if none.woken() != nil {
		t.Error("a nil Kick has a channel a pass would wait on")
	}
}

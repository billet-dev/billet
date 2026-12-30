package server

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/state"
)

// beforeRelease calls then once, when a finished job's release is all that is left to write for it.
type beforeRelease struct {
	*state.DB

	// refuses is how many times that is not recorded first.
	refuses atomic.Int64

	once sync.Once
	then func()
}

func (b *beforeRelease) PutPendingCompletion(ctx context.Context, c state.PendingCompletion,
) (state.PendingCompletionDisposition, error) {
	if c.ReleaseOnly && b.refuses.Add(-1) >= 0 {
		return state.PendingCompletionActionable, errors.New("the ledger did not record it")
	}
	got, err := b.DB.PutPendingCompletion(ctx, c)
	if c.ReleaseOnly {
		b.once.Do(b.then)
	}

	return got, err
}

// stuckAfter is how long a test lets the ledger's writer be held, or waits for a thing to be so: past
// it whatever waits is stuck, as a release that holds the listener's lock leaves every other user of it.
const stuckAfter = 30 * time.Second

// writerHeld takes the ledger's one writer, and gives it back when asked, when the test ends, or once
// the test is stuck behind it, which fails it.
func writerHeld(t *testing.T, db *state.DB) (letGo func()) {
	t.Helper()

	held, answer, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		ended <- db.Tx(context.WithoutCancel(t.Context()), func(*sql.Tx) error {
			close(held)
			<-answer

			return nil
		})
	}()
	select {
	case <-held:
	case err := <-ended:
		t.Errorf("the writer was not taken: %v", err)

		return func() {}
	}

	var stuck *time.Timer
	letGo = sync.OnceFunc(func() {
		stuck.Stop()
		close(answer)
		if err := <-ended; err != nil {
			t.Errorf("the writer's holder: %v", err)
		}
	})
	stuck = time.AfterFunc(stuckAfter, func() {
		t.Errorf("something still waited after %s of the ledger's silence", stuckAfter)
		letGo()
	})
	t.Cleanup(letGo)

	return letGo
}

// afterWrites calls then after each committed write, on the goroutine that wrote, before the writer's
// caller hears of it.
type afterWrites struct{ then func() }

func (afterWrites) WriteWaited(time.Duration) {}

func (afterWrites) WriteRetried() {}

func (a afterWrites) WriteHeld(_ time.Duration, committed bool) {
	if committed {
		a.then()
	}
}

// aFinishedJobBesideAnother is a listener holding two jobs' leases, the first of which GitHub has
// said is over.
func aFinishedJobBesideAnother(t *testing.T, then func(*completionStates)) (s *completionStates, finished, other *alloc.Lease) {
	t.Helper()

	s = newCompletionStates(t)
	finished = s.open(t, s.own, "host-1", statesRequest)
	other = s.open(t, s.own, "host-1", statesRequest+1)
	s.holds(finished)
	s.holds(other)
	s.l.completionStore = &beforeRelease{DB: s.db, then: func() { then(s) }}
	t.Cleanup(s.l.attempts.Wait)

	return s, finished, other
}

// ends has GitHub's message of a job's end handled, and every attempt at it begun and not waited for.
func (s *completionStates) ends(t *testing.T, ctx context.Context, lease *alloc.Lease) {
	t.Helper()

	if err := s.l.handle(t.Context(), &Message{MessageID: 5, Statistics: &Statistics{TotalAssignedJobs: 1},
		Completed: []dispatch.Job{finishedJob(lease, "Succeeded")}}); err != nil {
		t.Fatal(err)
	}
	s.l.retryCleanup(ctx)
}

// releasing says whether a release is out without the lock, which it takes to ask.
func (s *completionStates) releasing(lease *alloc.Lease) bool {
	s.l.mu.Lock()
	defer s.l.mu.Unlock()

	return s.l.releaseOut(lease.ID)
}

// awaitRelease waits until a release is out.
func (s *completionStates) awaitRelease(t *testing.T, lease *alloc.Lease) {
	t.Helper()

	ctx, end := context.WithTimeout(t.Context(), stuckAfter)
	defer end()
	waitUntil(ctx, t, "the release to be out", func() bool { return s.releasing(lease) })
}

func (s *completionStates) renews(lease *alloc.Lease) bool {
	s.l.mu.Lock()
	defer s.l.mu.Unlock()

	return s.l.running[lease.RequestID] != nil && s.l.running[lease.RequestID].ID == lease.ID
}

// over checks that a finished job's lease is given back and nothing of it is left here, and that the
// other job is untouched and none was counted lost.
func (s *completionStates) over(t *testing.T, finished, other *alloc.Lease) {
	t.Helper()

	s.endedAs(t, finished, alloc.PhaseDone)
	if s.renews(finished) || s.releasing(finished) || len(s.kept()) != 0 {
		t.Errorf("of the finished job this listener still renews: %t, releases: %t, owes: %v",
			s.renews(finished), s.releasing(finished), s.kept())
	}
	s.unharmed(t, other)
	if len(s.asked) != 1 {
		t.Errorf("machines asked to end: %v, want the finished job's once", s.asked)
	}
}

func (s *completionStates) unharmed(t *testing.T, other *alloc.Lease) {
	t.Helper()

	if got, err := s.a.Lease(t.Context(), other.ID); err != nil || got.Phase != other.Phase || !s.renews(other) {
		t.Errorf("the other job's lease reads %+v, %v, renewed here: %t", got, err, s.renews(other))
	}
	if lost := s.l.lostRunning(); lost != 0 || strings.Contains(s.log.String(), "lost a") {
		t.Errorf("%d running jobs counted lost, want none\n%s", lost, s.log.String())
	}
}

// A RELEASE THAT WAITS FOR THE LEDGER'S WRITER HOLDS NOTHING ELSE UP: the tier's renewals have their
// turn and their own bound, and what it advertises can be read.
func TestAReleaseWaitsForTheLedgerWithoutTheLock(t *testing.T) {
	t.Parallel()

	var letGo func()
	hung := make(chan struct{})
	s, finished, other := aFinishedJobBesideAnother(t, func(s *completionStates) {
		letGo = writerHeld(t, s.db)
		close(hung)
	})
	s.ends(t, t.Context(), finished)
	<-hung
	s.awaitRelease(t, finished)

	for range 2 {
		pass, end := context.WithTimeout(t.Context(), 100*time.Millisecond)
		s.l.heartbeatPass(pass)
		end()
	}
	if got := s.l.committedCapacity(); got != 2 {
		t.Errorf("advertises at least %d, want both jobs", got)
	}
	if !s.releasing(finished) || !s.renews(finished) {
		t.Errorf("meanwhile the release is out: %t, its lease renewed: %t", s.releasing(finished), s.renews(finished))
	}
	s.unharmed(t, other)

	letGo()
	s.l.attempts.Wait()
	s.l.heartbeatPass(t.Context())
	s.over(t, finished, other)
}

// A LEASE ITS OWN JOB'S RELEASE HAS JUST ENDED IS NOT A LOST JOB, where a renewal is answered between
// the ledger's word and this listener's own record.
func TestARenewalBetweenAReleaseAndItsRecordCountsNoLostJob(t *testing.T) {
	t.Parallel()

	var passes int
	s, finished, other := aFinishedJobBesideAnother(t, func(s *completionStates) {
		s.db.Observe(afterWrites{then: func() {
			s.db.Observe(nil)
			if _, err := s.a.Lease(t.Context(), s.finishing); !errors.Is(err, alloc.ErrLeaseNotFound) {
				t.Errorf("the write was not the release: %v", err)
			}
			s.l.heartbeatPass(t.Context())
			passes++
		}})
	})
	s.finishing = finished.ID
	s.ends(t, t.Context(), finished)
	s.l.attempts.Wait()

	if passes != 1 {
		t.Fatalf("%d renewals between the two, want one", passes)
	}
	s.over(t, finished, other)
}

// NOR WHERE THE RELEASE IS THE RETRY OF ONE whose obligation could not be recorded, which left the
// lease in running.
func TestARenewalBetweenARetriedReleaseAndItsRecordCountsNoLostJob(t *testing.T) {
	t.Parallel()

	var passes int
	s, finished, other := aFinishedJobBesideAnother(t, func(s *completionStates) {
		s.db.Observe(afterWrites{then: func() {
			s.db.Observe(nil)
			if _, err := s.a.Lease(t.Context(), s.finishing); !errors.Is(err, alloc.ErrLeaseNotFound) {
				t.Errorf("the write was not the release: %v", err)
			}
			s.l.heartbeatPass(t.Context())
			passes++
		}})
	})
	s.finishing = finished.ID
	store, ok := s.l.completionStore.(*beforeRelease)
	if !ok {
		t.Fatal("the listener records completions elsewhere")
	}
	store.refuses.Store(1)
	s.ends(t, t.Context(), finished)
	s.l.attempts.Wait()
	if passes != 0 || !s.renews(finished) {
		t.Fatalf("%d renewals so far, and the lease renewed here: %t; want it kept, unreleased", passes, s.renews(finished))
	}

	s.settle(t)
	if passes != 1 {
		t.Fatalf("%d renewals between the two, want one", passes)
	}
	s.over(t, finished, other)
}

// NOR WHERE THE RENEWAL WAS OUT FIRST: it holds the lock until it is answered, so the release is
// written only after it.
func TestARenewalAlreadyOutIsAnsweredBeforeTheRelease(t *testing.T) {
	t.Parallel()

	out, answered := make(chan struct{}), make(chan struct{})
	s, finished, other := aFinishedJobBesideAnother(t, func(s *completionStates) {
		s.l.heartbeatRenew = func() {
			close(out)
			// LONG ENOUGH FOR A RELEASE THAT WAITED FOR NOTHING to have been written.
			time.Sleep(200 * time.Millisecond)
			if s.l.releaseOut(s.finishing) {
				t.Error("the release began while a renewal was out")
			}
			if _, err := s.a.Lease(t.Context(), s.finishing); err != nil {
				t.Errorf("the lease ended while its renewal was out: %v", err)
			}
		}
		go func() {
			defer close(answered)
			s.l.heartbeatPass(t.Context())
		}()
		<-out
	})
	s.finishing = finished.ID
	s.ends(t, t.Context(), finished)
	s.l.attempts.Wait()
	<-answered
	s.l.heartbeatRenew = nil
	s.over(t, finished, other)
}

// A RELEASE THAT WAS NOT WRITTEN, OR WHOSE END NOBODY CAN SAY, KEEPS THE ROOM AND IS ASKED AGAIN. The
// mark is gone either way, so the lease is never one that nobody renews and nobody gives back.
func TestAReleaseWithNoAnswerIsAskedAgain(t *testing.T) {
	t.Parallel()

	for name, landed := range map[string]bool{"not written": false, "written, and the answer lost": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var letGo func()
			hung := make(chan struct{})
			s, finished, other := aFinishedJobBesideAnother(t, func(s *completionStates) {
				letGo = writerHeld(t, s.db)
				close(hung)
			})
			ctx, giveUp := context.WithCancel(t.Context())
			s.ends(t, ctx, finished)
			<-hung
			s.awaitRelease(t, finished)
			giveUp()
			s.l.attempts.Wait()

			if s.releasing(finished) || len(s.kept()) != 1 || s.kept()[0] != workID(finished.ID) {
				t.Errorf("after the write failed the release is out: %t, and owed: %v", s.releasing(finished), s.kept())
			}
			letGo()
			if landed {
				s.end(t, finished)
			} else if got, err := s.a.Lease(t.Context(), finished.ID); err != nil || got.Phase != finished.Phase {
				t.Errorf("its lease reads %+v, %v, want its room kept", got, err)
			}
			s.l.heartbeatPass(t.Context())
			s.settle(t)
			s.over(t, finished, other)
		})
	}
}

// A WRITE THAT PANICS LEAVES NO MARK AND NO LOCK HELD, so whoever recovers finds the lease renewed.
func TestAReleaseThatPanicsLeavesNoMark(t *testing.T) {
	t.Parallel()

	s, finished, other := aFinishedJobBesideAnother(t, func(s *completionStates) {
		s.db.Observe(afterWrites{then: func() {
			s.db.Observe(nil)
			if _, err := s.a.Lease(t.Context(), s.finishing); !errors.Is(err, alloc.ErrLeaseNotFound) {
				t.Errorf("the write was not the release: %v", err)
			}
			panic("the write")
		}})
	})
	s.finishing = finished.ID
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the write did not panic")
			}
		}()
		s.l.complete(t.Context(), finishedJob(finished, "Succeeded"))
	}()
	if !s.l.mu.TryLock() {
		t.Fatal("the lock is still held")
	}
	s.l.mu.Unlock()
	if s.releasing(finished) {
		t.Error("the release is still marked out")
	}
	if !s.renews(finished) || !s.renews(other) {
		t.Error("a lease is no longer renewed here")
	}
}

// A SECOND MESSAGE OF THE SAME END, OR AN OPERATOR'S FORCE, while the release is out neither ends
// the machine again nor keeps anything of the job.
func TestWhatComesDuringAReleaseIsNotActedOnTwice(t *testing.T) {
	t.Parallel()

	// EACH ANSWERS WHAT WAITS FOR IT, for one that the ledger keeps waiting too.
	for name, comes := range map[string]func(*testing.T, *completionStates, *alloc.Lease) (join func()){
		"a second message, whichever comes first": func(t *testing.T, s *completionStates, lease *alloc.Lease) func() {
			t.Helper()
			handled := make(chan error, 1)
			go func() {
				handled <- s.l.handle(t.Context(), &Message{MessageID: 6, Statistics: &Statistics{TotalAssignedJobs: 1},
					Completed: []dispatch.Job{finishedJob(lease, "Succeeded")}})
			}()

			return func() {
				if err := <-handled; err != nil {
					t.Error(err)
				}
			}
		},
		"a second message, recorded": func(t *testing.T, s *completionStates, lease *alloc.Lease) func() {
			t.Helper()
			s.l.parkCompletion(t.Context(), finishedJob(lease, "Succeeded"))

			return func() {}
		},
		"the cleanup clock": func(t *testing.T, s *completionStates, _ *alloc.Lease) func() {
			t.Helper()
			s.l.retryCleanup(t.Context())

			return func() {}
		},
		"a force": func(t *testing.T, s *completionStates, lease *alloc.Lease) func() {
			t.Helper()
			if done := s.l.destroyAll(t.Context(), true, map[workID]bool{workID(lease.ID): true}); done[workID(lease.ID)] {
				t.Error("the force says it ended a machine another attempt had ended")
			}

			return func() { s.said(t, "still inside a destroy for it") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var letGo func()
			hung := make(chan struct{})
			s, finished, other := aFinishedJobBesideAnother(t, func(s *completionStates) {
				letGo = writerHeld(t, s.db)
				close(hung)
			})
			s.ends(t, t.Context(), finished)
			<-hung
			s.awaitRelease(t, finished)

			join := comes(t, s, finished)

			letGo()
			join()
			s.l.attempts.Wait()
			s.settle(t)
			s.over(t, finished, other)
		})
	}
}

// A RESTART WHILE THE RELEASE IS OUT REPEATS THE RELEASE ALONE.
func TestARestartDuringAReleaseRepeatsOnlyTheRelease(t *testing.T) {
	t.Parallel()

	var letGo func()
	hung := make(chan struct{})
	s, finished, _ := aFinishedJobBesideAnother(t, func(s *completionStates) {
		letGo = writerHeld(t, s.db)
		close(hung)
	})
	ctx, stop := context.WithCancel(t.Context())
	s.ends(t, ctx, finished)
	<-hung
	s.awaitRelease(t, finished)
	stop()
	s.l.attempts.Wait()
	letGo()

	s.restart(t)
	s.settle(t)
	s.endedAs(t, finished, alloc.PhaseDone)
	if len(s.asked) != 1 || len(s.kept()) != 0 {
		t.Errorf("machines asked to end: %v, still owed: %v", s.asked, s.kept())
	}
}

package nodeplane

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/dispatch"
)

// GITHUB IS ASKED ONCE ABOUT A JOB WHOSE ANSWER IT DECIDED, however many of the
// job's calls ask at once, and every one of them gets that job's answer. The
// callers run in a bubble, so synctest.Wait proves every one of them is parked
// on the question in flight before it is answered.
func TestAJobsAuthorityIsAskedOnceAndRemembered(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var memory authorityMemory
		var asked atomic.Int64
		now := time.Now()
		binding := alloc.PoolRunner{JobID: "job-1", RunID: 31}
		want := dispatch.CacheAuthority{LeaseID: "l1", JobID: "job-1", RunID: 31, Proven: true, WriteOwnRef: true}
		release := make(chan struct{})
		decided := func(context.Context) (dispatch.CacheAuthority, bool) {
			asked.Add(1)
			<-release

			return want, true
		}

		const callers = 8
		answers := make(chan dispatch.CacheAuthority, callers)
		for range callers {
			go func() {
				answer, _ := memory.resolve(t.Context(), "l1", binding, now, decided, discard)
				answers <- answer
			}()
		}
		synctest.Wait()
		if got := asked.Load(); got != 1 || len(answers) != 0 {
			t.Errorf("with every caller waiting, GitHub was asked %d times and %d answered; want one question",
				got, len(answers))
		}
		close(release)
		for range callers {
			if got := <-answers; got != want {
				t.Errorf("a caller was answered %+v, want %+v", got, want)
			}
		}
		if got, _ := memory.resolve(t.Context(), "l1", binding, now.Add(authorityDecidedFor-time.Second), decided,
			discard); got != want {
			t.Errorf("the remembered answer was %+v, want %+v", got, want)
		}
		if asked.Load() != 1 {
			t.Errorf("GitHub was asked %d times about one decided job, want once", asked.Load())
		}
	})
}

// ANOTHER JOB IS NEVER ANSWERED FROM A JOB'S QUESTION, nor waits behind it: a
// different key is asked and answered while the first is still in flight.
func TestAnotherJobIsAskedOnItsOwnWhileTheFirstIsInFlight(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var memory authorityMemory
		now := time.Now()
		first := dispatch.CacheAuthority{LeaseID: "l1", JobID: "job-1", RunID: 31, Proven: true}
		second := dispatch.CacheAuthority{LeaseID: "l1", JobID: "job-2", RunID: 32}
		release := make(chan struct{})
		firstDone, secondDone := make(chan dispatch.CacheAuthority, 1), make(chan dispatch.CacheAuthority, 1)
		defer func() {
			close(release)
			if got := <-firstDone; got != first {
				t.Errorf("the first job was answered %+v, want its own %+v", got, first)
			}
		}()
		go func() {
			answer, _ := memory.resolve(t.Context(), "l1", alloc.PoolRunner{JobID: "job-1", RunID: 31}, now,
				func(context.Context) (dispatch.CacheAuthority, bool) {
					<-release

					return first, true
				}, discard)
			firstDone <- answer
		}()
		synctest.Wait()
		go func() {
			answer, _ := memory.resolve(t.Context(), "l1", alloc.PoolRunner{JobID: "job-2", RunID: 32}, now,
				func(context.Context) (dispatch.CacheAuthority, bool) { return second, true }, discard)
			secondDone <- answer
		}()
		synctest.Wait()
		select {
		case got := <-secondDone:
			if got != second {
				t.Errorf("the second job was answered %+v, want its own %+v", got, second)
			}
		default:
			t.Error("the second job waited behind the first job's question")
			close(release)
			release = make(chan struct{})
			<-secondDone
		}
	})
}

// A COULD-NOT-TELL ANSWER STANDS ONLY ITS BRIEF WHILE, and is never kept as
// though GitHub had decided it.
func TestACouldNotTellAnswerIsAskedAgainSoon(t *testing.T) {
	t.Parallel()

	var memory authorityMemory
	now := time.Now()
	binding := alloc.PoolRunner{JobID: "job-1", RunID: 31}
	var asked atomic.Int64
	unproven := dispatch.CacheAuthority{LeaseID: "l2", JobID: "job-1", RunID: 31}
	couldNotTell := func(context.Context) (dispatch.CacheAuthority, bool) {
		asked.Add(1)

		return unproven, false
	}
	for _, at := range []time.Duration{0, authorityUndecidedFor - time.Second, authorityUndecidedFor} {
		got, decided := memory.resolve(t.Context(), "l2", binding, now.Add(at), couldNotTell, discard)
		if got != unproven || decided {
			t.Fatalf("at %s the answer was %+v, decided %v; want %+v, undecided", at, got, decided, unproven)
		}
	}
	if asked.Load() != 2 {
		t.Fatalf("a could-not-tell answer was asked %d times, want twice across its interval", asked.Load())
	}
}

// A QUESTION THAT PANICS STILL ANSWERS ITS CALLERS, with nothing proven, and is
// recovered where it runs, off any request, rather than ending the plane.
func TestAPanickingQuestionReleasesItsWaiters(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var memory authorityMemory
		now := time.Now()
		binding := alloc.PoolRunner{JobID: "job-1", RunID: 31}
		release := make(chan struct{})
		started := make(chan dispatch.CacheAuthority, 1)
		go func() {
			answer, _ := memory.resolve(t.Context(), "l1", binding, now, func(context.Context) (dispatch.CacheAuthority, bool) {
				<-release
				panic("github client")
			}, discard)
			started <- answer
		}()
		synctest.Wait()
		waiter := make(chan dispatch.CacheAuthority, 1)
		go func() {
			answer, _ := memory.resolve(t.Context(), "l1", binding, now, func(context.Context) (dispatch.CacheAuthority, bool) {
				return dispatch.CacheAuthority{Proven: true}, true
			}, discard)
			waiter <- answer
		}()
		synctest.Wait()
		close(release)
		for name, answers := range map[string]chan dispatch.CacheAuthority{"the starter": started, "a waiter": waiter} {
			if got := <-answers; got.Proven {
				t.Errorf("%s behind a panicked question was answered %+v, want nothing proven", name, got)
			}
		}
	})
}

// discard is a logger for the memory's reads that says nothing.
var discard = slog.New(slog.DiscardHandler)

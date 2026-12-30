package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

// jobCancelled is GitHub's completion of the job a runner was launched for, cancelled before any runner took
// it: its request is the launch's, and it names no runner.
func jobCancelled() dispatch.Job { return finishedJob(nil, "canceled") }

// ranAnother is the completion of the job a lease's runner was given instead, by the request it was
// launched for.
func ranAnother(lease *alloc.Lease, result string) dispatch.Job {
	job := finishedJob(lease, result)
	job.RunID, job.JobID, job.RunnerID = 8, "job-78", 91

	return job
}

// result is what GitHub concluded of the job a lease ran, as recorded.
func (s *completionStates) result(t *testing.T, lease *alloc.Lease) string {
	t.Helper()

	result, err := s.a.RecordedJobResult(t.Context(), lease.ID)
	if err != nil {
		t.Fatal(err)
	}

	return result
}

// noneOnRecord fails for any completion on record, settled or not.
func (s *completionStates) noneOnRecord(t *testing.T, when string) {
	t.Helper()

	rows, err := s.db.PendingCompletions(t.Context(), s.own)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("%s: %+v is on record, want nothing", when, rows)
	}
}

// A CANCELLATION TOLD AFTER THE RUNNER'S OWN COMPLETION CHANGES NOTHING: not the result, the destroy
// already sent or still owed, nor another lease with the request.
func TestACancellationAfterTheRunnersCompletionChangesNothing(t *testing.T) {
	t.Parallel()

	for _, owed := range []bool{false, true} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.holds(lease)
		if owed {
			s.answer = errUnacknowledged
		}
		s.delivers(t, ranAnother(lease, "Succeeded"))
		other := s.open(t, s.own, "host-2", statesRequest)
		sent := slices.Clone(s.asked)
		if len(sent) == 0 {
			t.Fatal("the runner's own completion sent nothing, so this proves nothing")
		}
		if owed {
			s.l.retryFirst, s.l.retryMax = time.Hour, time.Hour
			s.settle(t)
			sent = slices.Clone(s.asked)
		}

		s.deliversAs(t, 6, jobCancelled())

		if owed {
			s.want(t, "after the cancellation", sent, true, lease, other)
		} else {
			s.want(t, "after the cancellation", sent, false, other)
		}
		if got := s.result(t, lease); got != "Succeeded" {
			t.Errorf("owed %t: the job is recorded as %q, want Succeeded", owed, got)
		}
		if row := s.owed(t); owed && (row.Result != "Succeeded" || row.JobID != "job-78" || row.LeaseID != lease.ID) {
			t.Errorf("the completion on record is %+v, want the runner's own", row)
		}
		if got := s.result(t, other); got != "" {
			t.Errorf("the other lease's job is recorded as %q, want nothing", got)
		}
	}
}

// A CANCELLATION TOLD FIRST IS ONLY A HINT, since the runner may already have another job. GitHub refuses its
// removal then, the lease goes on with nothing recorded on it, and the runner's own completion is
// handled as if the hint had never come, whatever restarts in between.
func TestACancellationBeforeTheRunnersCompletionIsOnlyAHint(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                     string
		restarted, again, failed bool
	}{
		{name: "in one process"},
		{name: "across a restart", restarted: true},
		{name: "told again after a restart", restarted: true, again: true},
		{name: "to a job that failed", failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			lease := s.open(t, s.own, "host-1", statesRequest)
			s.holds(lease)
			s.journal(t, lease, "")
			name := ranAnother(lease, "").RunnerName
			s.registry.busy[name] = true

			// NO JOB IS COUNTED, so the pool takes the runner for surplus and asks GitHub, which refuses.
			s.unacknowledged = tc.again
			s.delivers(t, jobCancelled())
			hinted := func(when string) {
				t.Helper()
				s.want(t, when, nil, false, lease)
				s.noneOnRecord(t, when)
				if got := s.result(t, lease); got != "" {
					t.Errorf("%s: the lease's job is recorded as %q, want nothing", when, got)
				}
			}
			hinted("after the cancellation")
			if !slices.Contains(s.registry.names, name) {
				t.Fatal("GitHub was not asked, so its refusal proves nothing")
			}

			if tc.restarted {
				s.restart(t)
			}
			if tc.again {
				// THE SAME MESSAGE, whose acknowledgement GitHub never got.
				s.unacknowledged = false
				s.delivers(t, jobCancelled())
				hinted("after it was told again")
			}

			delete(s.registry.busy, name)
			result := map[bool]string{false: "Succeeded", true: "Failed"}[tc.failed]
			s.deliversAs(t, 7, ranAnother(lease, result))

			s.want(t, "after the runner's own", []string{endOf(lease.ID, "host-1", alloc.PhaseDone, result)}, false)
			if got := s.result(t, lease); got != result {
				t.Errorf("the job is recorded as %q, want %s", got, result)
			}
		})
	}
}

// A CANCELLATION TOLD AGAIN TO THE NEXT PROCESS ends nothing: GitHub delivers one to a new session, by when
// the runner runs another job, or is over and its request another lease's.
func TestACancellationToldAgainAfterARestartEndsNothing(t *testing.T) {
	t.Parallel()

	t.Run("its runner has another job", func(t *testing.T) {
		t.Parallel()

		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.journal(t, lease, "")
		s.starts(t, lease, 91)
		s.unacknowledged = true
		s.delivers(t, jobCancelled())
		s.restart(t)
		s.unacknowledged = false

		s.delivers(t, jobCancelled())

		s.want(t, "told again", nil, false, lease)
		s.noneOnRecord(t, "told again")
		if len(s.registry.names) != 0 || s.result(t, lease) != "" {
			t.Errorf("GitHub was asked to remove %q, and the job is recorded as %q", s.registry.names, s.result(t, lease))
		}
	})
	t.Run("its runner's lease is over", func(t *testing.T) {
		t.Parallel()

		s := newCompletionStates(t)
		over := s.open(t, s.own, "host-1", statesRequest)
		s.journal(t, over, "")
		s.registry.busy[provider.InstanceName(over.ID)] = true
		s.unacknowledged = true
		s.delivers(t, jobCancelled())
		s.want(t, "told once", nil, false, over)
		s.end(t, over)
		other := s.open(t, s.own, "host-1", statesRequest)
		s.restart(t)
		s.unacknowledged = false

		s.delivers(t, jobCancelled())

		s.want(t, "told again", nil, false, other)
		s.noneOnRecord(t, "told again")
		if got := s.result(t, over) + s.result(t, other); got != "" {
			t.Errorf("a job is recorded as %q, want nothing", got)
		}
	})
}

// A RUNNER THAT IS NOT BILLET'S ENDS NOTHING OF BILLET'S, though the lease held has the completion's request.
// The log calls it what it is, so it is not read for one of billet's.
func TestACompletionOfAForeignRunnerEndsNothing(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.holds(lease)
	job := finishedJob(nil, "Succeeded")
	job.RunnerName = "somebody-elses"

	s.delivers(t, job)

	s.want(t, "after it", nil, false, lease)
	s.noneOnRecord(t, "after it")
	if s.holding() != lease.ID || s.acknowledged != 1 {
		t.Errorf("holding %q with %d messages acknowledged, want %s and one", s.holding(), s.acknowledged, lease.ID)
	}
	s.said(t, "not one of billet's", "foreign_runner=somebody-elses")
	if strings.Contains(s.log.String(), " runner=somebody-elses") {
		t.Errorf("the log names it as a runner of billet's:\n%s", s.log.String())
	}
}

// ONLY A CANCELLED JOB IS KNOWN TO COME WITH NO RUNNER, so one of any other result is warned of and counted, and
// ends nothing either.
func TestAnUncancelledCompletionWithNoRunnerIsWarnedOf(t *testing.T) {
	t.Parallel()

	for result, want := range map[string]int{"canceled": 0, "Canceled": 0, "Succeeded": 1, "failed": 1, "": 1} {
		s := newCompletionStates(t)
		told := &recordedTimings{}
		s.l.timings = &ListenerTimings{}
		s.l.timings.Observe(told)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.holds(lease)

		s.delivers(t, finishedJob(nil, result))

		s.want(t, result, nil, false, lease)
		s.noneOnRecord(t, result)
		if told.unnamed != want {
			t.Errorf("%q: counted %d times, want %d", result, told.unnamed, want)
		}
		if warned := strings.Contains(s.log.String(), "without being cancelled"); warned != (want == 1) {
			t.Errorf("%q: warned of %t, want %t:\n%s", result, warned, want == 1, s.log.String())
		}
	}
}

// THE LOG SAYS WHICH JOB ENDED beside the request, which is the one the runner was launched for.
func TestACompletedJobIsLoggedByItsOwnID(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.journal(t, lease, "")
	s.starts(t, lease, 91)
	s.answer = errUnacknowledged
	job := ranAnother(lease, "Succeeded")
	job.RequestID = 78

	s.delivers(t, job)

	s.said(t, "received a completed job", "request=77", "job=job-78")
	if row := s.owed(t); row == nil || row.JobID != "job-78" || row.RunID != 8 {
		t.Errorf("recorded as %+v, want the job that ran", row)
	}
}

// A COPY WITH NO RESULT TAKES NOTHING FROM THE ONE KEPT, and what is only to be written down of one lease is not
// another's: a completion for the request's next lease is ended though the first's tombstone has
// not landed.
func TestWhatIsKeptOfOneLeaseDecidesNothingForAnother(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	first := s.open(t, s.own, "host-1", statesRequest)
	s.arrives(t, 5, finishedJob(first, "Succeeded"))
	s.arrives(t, 5, finishedJob(first, ""))
	if entry := s.l.work(workID(first.ID)); entry == nil || entry.job.Result != "Succeeded" {
		t.Fatalf("kept as %+v, want the result it was told first", entry)
	}
	s.l.work(workID(first.ID)).retireOnly = true
	s.end(t, first)

	second := s.open(t, s.own, "host-2", statesRequest)
	later := finishedJob(second, "Failed")
	later.JobID = "job-99"
	if got := s.arrives(t, 1, later); got != state.PendingCompletionActionable {
		t.Fatalf("the next lease's completion is answered %v", got)
	}
	s.settle(t)

	s.want(t, "settled", []string{endOf(second.ID, "host-2", alloc.PhaseDone, "Failed")}, false)
}

// A COMPLETION TOLD AGAIN SENDS NOTHING MORE, whether the first's destroy is still out or its machine is gone
// and only its tombstone is left to write.
func TestACompletionToldAgainSendsOneDestroy(t *testing.T) {
	t.Parallel()

	t.Run("its destroy is out", func(t *testing.T) {
		t.Parallel()

		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		again := 0
		s.during = func() {
			again++
			if again > 1 {
				return
			}
			s.arrives(t, 6, finishedJob(lease, ""))
			s.l.retryCleanup(t.Context())
		}

		s.delivers(t, finishedJob(lease, "Succeeded"))

		s.want(t, "settled", []string{endOf(lease.ID, "host-1", alloc.PhaseDone, "Succeeded")}, false)
	})
	t.Run("only its tombstone is left", func(t *testing.T) {
		t.Parallel()

		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.holds(lease)
		sent := []string{endOf(lease.ID, "host-1", alloc.PhaseDone, "Succeeded")}
		// REFUSED FROM THE TOMBSTONE ON, once the machine is ended and its room given back.
		s.l.completionStore = &retiring{DB: s.db, during: func() {
			if err := refuseWrites(s.db, "UPDATE", "pending_completions"); err != nil {
				t.Error(err)
			}
		}}
		s.arrives(t, 5, finishedJob(lease, "Succeeded"))
		s.settle(t)
		s.want(t, "with the tombstone refused", sent, true)
		if err := allowWrites(s.db, "pending_completions"); err != nil {
			t.Fatal(err)
		}

		s.arrives(t, 6, finishedJob(lease, "Succeeded"))
		s.settle(t)

		s.want(t, "settled", sent, false)
	})
}

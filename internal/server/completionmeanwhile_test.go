package server

import (
	"context"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
)

// A COMPLETION IS TAKEN AS SOON AS WHAT IS OWED FOR ITS LEASE IS FOUND, before GitHub is asked anything. An
// attempt ending meanwhile, as a failed launch's does once its runner turns out busy, would drop what does
// not know of it, and the message is acknowledged by then: nothing else would ever end the lease.
func TestACompletionIsTakenBeforeAnythingElseCanEndWhatIsOwed(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	id := workID(lease.ID)
	s.l.askAgain(id, dispatch.Job{RequestID: statesRequest})
	registry := &asking{RunnerRegistry: s.registry, during: func() {
		s.l.mu.Lock()
		defer s.l.mu.Unlock()

		if entry := s.l.work(id); entry == nil || entry.job.Result != "Succeeded" {
			t.Errorf("while GitHub was asked %+v was kept, want it to know of the completion", entry)
		}
	}}
	s.l.registry = registry

	if !s.l.parkCompletion(t.Context(), finishedJob(lease, "Succeeded")) || registry.during != nil {
		t.Fatal("the completion was not kept, or GitHub was not asked, so this proves nothing")
	}
}

// AND A FAILED LAUNCH'S QUESTION THAT CLOSES AS BUSY LEAVES IT to end the lease.
func TestACompletionOutlivesTheFailedLaunchsQuestion(t *testing.T) {
	t.Parallel()

	f := newFailedLaunch(t, true, (*failedLaunch).unread)
	f.l.backgroundLaunches = true
	f.readable(t)
	f.started(t, 78, "job-78")
	id := workID(f.lease.ID)
	f.l.mu.Lock()
	entry := f.l.work(id)
	f.l.mu.Unlock()
	f.completes(t, "job-78", "Succeeded")

	// THE ATTEMPT BEGAN BEFORE IT CAME.
	f.l.retryFailedLaunch(t.Context(), id, entry)

	if f.l.work(id) != entry {
		t.Fatal("the completion went with the question")
	}
	f.settle(t)
	if len(f.bound) != 1 {
		t.Errorf("its machine was ended by %v, want one destroy", f.bound)
	}
	f.settled(t)
}

// WORK SETTLED WITHOUT ITS COMPLETION, WHICH CAME MEANWHILE, is kept until that one is settled too, and
// dropped once it is.
func TestWorkToldOfItsCompletionMeanwhileIsNotDropped(t *testing.T) {
	t.Parallel()

	settle := map[string]func(*completionStates, context.Context, workID, dispatch.Job){
		"as its tombstone is written": func(s *completionStates, ctx context.Context, id workID, job dispatch.Job) {
			s.l.mu.Lock()
			entry := s.l.work(id)
			s.l.mu.Unlock()
			s.l.retireParked(ctx, id, entry, job)
		},
		"as it is settled": func(s *completionStates, ctx context.Context, id workID, job dispatch.Job) {
			s.l.settleCompletion(ctx, id, job)
		},
		"as its node takes it over": func(s *completionStates, ctx context.Context, id workID, job dispatch.Job) {
			s.answer = dispatch.ErrCustody
			s.l.completeWork(ctx, id, job)
		},
	}
	for name, settled := range settle {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			lease := s.open(t, s.own, "host-1", statesRequest)
			id := workID(lease.ID)
			snapshot := dispatch.Job{RequestID: statesRequest}
			s.l.mu.Lock()
			s.l.keepWork(id, &pendingCleanup{job: finishedJob(lease, "Succeeded")})
			s.l.mu.Unlock()

			settled(s, t.Context(), id, snapshot)
			if got := s.kept(); len(got) != 1 {
				t.Fatalf("kept %+v, want the completion that came meanwhile", got)
			}

			s.l.mu.Lock()
			s.l.work(id).job = snapshot
			s.l.mu.Unlock()
			settled(s, t.Context(), id, snapshot)
			if got := s.kept(); len(got) != 0 {
				t.Errorf("kept %+v with no completion to settle, want nothing", got)
			}
		})
	}
}

// A NODE'S WORD THAT NOTHING RAN GIVES NO ROOM BACK ONCE A JOB'S COMPLETION SAYS OTHERWISE, though it comes
// while the machine is being asked for by its request alone, which no node answers for.
func TestACompletionDuringARetirementsUnboundDestroyKeepsTheLease(t *testing.T) {
	t.Parallel()

	for _, comes := range []bool{false, true} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.l.provedGone(lease.ID)
		if comes {
			s.during = func() {
				s.l.mu.Lock()
				s.l.keepWork(workID(lease.ID), &pendingCleanup{job: finishedJob(lease, "Succeeded")})
				s.l.mu.Unlock()
			}
		}
		job := dispatch.Job{RequestID: statesRequest, RunnerName: provider.InstanceName(lease.ID)}

		err := s.l.destroyRetired(t.Context(), job, lease)

		if len(s.asked) != 1 {
			t.Fatalf("asked %q, want the one destroy by request", s.asked)
		}
		if owes := err != nil; owes != comes || comes && err != errCompletionOwes { //nolint:errorlint // the very sentinel
			t.Errorf("a completion came %t: %v, want it left to the completion only then", comes, err)
		}
	}
}

// A PROMISE IS GIVEN BACK ONLY FOR THE JOB IT WAS MADE TO: another job's cancellation can carry its request.
func TestACancellationGivesBackOnlyItsOwnJobsPromise(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		job   string
		given bool
	}{{job: "job-77", given: true}, {job: "job-88"}} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.l.mu.Lock()
		s.l.acquiring[statesRequest] = &promise{lease: lease, at: time.Now(),
			actual: actualJobIdentity{job: tc.job, requests: []int64{statesRequest}}}
		s.l.mu.Unlock()

		s.l.endsNothing(&resolvedJob{job: jobCancelled(), cleanup: jobCancelled(),
			actual: actualJobIdentity{job: "job-77", requests: []int64{statesRequest}}})

		if given := s.l.acquiring[statesRequest] == nil; given != tc.given || given != (len(s.l.held) == 1) {
			t.Errorf("promised to %s: given back %t with %d held, want %t", tc.job, given, len(s.l.held), tc.given)
		}
	}
}

// A COMPLETION WITH NO RUNNER'S NAME IS A RUNNER'S OWN BY THE JOB'S ID, never by a request alone, nor against
// the runner's id it carries.
func TestAnUnnamedCompletionIsARunnersOwnOnlyByItsJob(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		job    string
		runner int64
		own    bool
	}{
		"its job":                         {job: "job-78", own: true},
		"its job and its runner":          {job: "job-78", runner: 91, own: true},
		"its job on another runner":       {job: "job-78", runner: 92},
		"no job id":                       {},
		"no job id, but the runner's own": {runner: 91},
		"another job":                     {job: "job-79"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			lease := s.open(t, s.own, "host-1", statesRequest)
			s.journal(t, lease, "")
			s.starts(t, lease, 91)

			got, err := s.l.resolveActualJob(t.Context(), dispatch.Job{RequestID: statesRequest, JobID: tc.job,
				RunnerID: tc.runner, Result: "Succeeded"}, resolveCompletion, nil)
			if err != nil {
				t.Fatal(err)
			}
			if own := namedLease(got.cleanup) == lease.ID; own != tc.own {
				t.Errorf("taken for the runner's own %t, want %t", own, tc.own)
			}
		})
	}
}

// A LATER COPY FILLS IN WHAT THE FIRST LACKED AND TAKES NOTHING AWAY, as the ledger keeps it.
func TestACompletionToldAgainOnlyFillsInWhatItLacked(t *testing.T) {
	t.Parallel()

	first := dispatch.Job{CompletionID: 5, RequestID: 1, RunID: 7, JobID: "job-77", Owner: "acme",
		Repository: "api", WorkflowRef: "ref", Event: "push"}
	entry := &pendingCleanup{job: dispatch.Job{RequestID: 1, JobID: "bought-for"}}
	entry.take(first)
	if entry.job != first {
		t.Fatalf("the first copy reads %+v, want it whole", entry.job)
	}

	want := first
	want.Result = "Succeeded"
	entry.take(dispatch.Job{CompletionID: 6, RequestID: 1, Result: "Failed", JobID: "job-88"})
	entry.take(dispatch.Job{RequestID: 1, Event: "not delivered"})
	entry.take(dispatch.Job{CompletionID: 6, RequestID: 1, Result: "Succeeded"})
	entry.take(dispatch.Job{CompletionID: 7, RequestID: 1, Result: "Canceled", RunID: 8, Owner: "other",
		Repository: "other", WorkflowRef: "other", Event: "other"})
	if entry.job != want {
		t.Errorf("kept %+v\nwant %+v", entry.job, want)
	}

	bare := &pendingCleanup{job: dispatch.Job{CompletionID: 6, RequestID: 1, Result: "Succeeded"}}
	bare.take(first)
	want.CompletionID = 6
	if bare.job != want {
		t.Errorf("filled in %+v\nwant %+v", bare.job, want)
	}
}

// AN ENTRY A NODE TOOK OVER IS KEPT AND MARKED IN ONE STEP.
func TestALeaseItsNodeTookOverIsKeptWithItsOutcome(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.holds(lease)

	s.l.parkInCustody(finishedJob(lease, "Succeeded"), lease, "", true)

	entry := s.l.work(workID(lease.ID))
	if entry == nil || !entry.inCustody || !entry.nodeAnswered || entry.lease != lease || entry.outcome != alloc.PhaseDone {
		t.Errorf("kept %+v, want it held by its node", entry)
	}
	if s.l.running[statesRequest] != nil {
		t.Error("its lease is still renewed here beside its node")
	}
}

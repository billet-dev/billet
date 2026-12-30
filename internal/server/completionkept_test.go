package server

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

// kept is what the listener is owed, by its id.
func (s *completionStates) kept() []workID {
	s.l.mu.Lock()
	defer s.l.mu.Unlock()

	ids := make([]workID, 0, len(s.l.cleanup))
	for id := range s.l.allWork() {
		ids = append(ids, id)
	}

	return ids
}

// arrives records a completion and parks it, as a message's does, with no pass of the cleanup loop.
func (s *completionStates) arrives(t *testing.T, message int64, job dispatch.Job) state.PendingCompletionDisposition {
	t.Helper()

	job.CompletionID = message
	got, err := s.l.recordCompletion(t.Context(), job)
	if err != nil {
		t.Fatal(err)
	}
	if got == state.PendingCompletionActionable {
		s.l.parkCompletion(t.Context(), job)
	}

	return got
}

// A LEASE THAT ENDED AFTER A FORCE CHOSE IT is over, and its request is not looked up for another.
func TestAForceOfAnEndedLeaseEndsNoOther(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	chosen := s.open(t, s.own, "host-1", statesRequest)
	other := s.open(t, s.own, "host-2", statesRequest)
	s.end(t, chosen)

	lease, _, ok := s.l.leaseToEnd(t.Context(), workID(chosen.ID), dispatch.Job{RequestID: statesRequest})
	if ok || lease != nil {
		t.Errorf("it would end %+v, asked for %s with %s open", lease, chosen.ID, other.ID)
	}
	if len(s.registry.names) != 0 {
		t.Errorf("GitHub was asked to remove %q", s.registry.names)
	}
}

// AND ONE STILL OPEN IS ENDED AS ITSELF.
func TestAForceOfALeaseNotHeldEndsThatLease(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	chosen := s.open(t, s.own, "host-1", statesRequest)
	s.open(t, s.own, "host-2", statesRequest)

	lease, outcome, ok := s.l.leaseToEnd(t.Context(), workID(chosen.ID), dispatch.Job{RequestID: statesRequest})
	if !ok || leaseIDOf(lease) != chosen.ID || outcome != alloc.PhaseDone {
		t.Errorf("it would end %+v as %q (%t), want %s", lease, outcome, ok, chosen.ID)
	}
}

// noticing stands in for the ledger, and has another handover noticed while its rows are read.
type noticing struct {
	*state.DB
	during func()
	err    error
}

func (n *noticing) PendingCompletions(ctx context.Context, tier string) ([]state.PendingCompletion, error) {
	rows, err := n.DB.PendingCompletions(ctx, tier)
	if n.during != nil {
		during := n.during
		n.during = nil
		during()
	}
	if n.err != nil {
		return nil, n.err
	}

	return rows, err
}

func (s *completionStates) handsOver(t *testing.T, lease *alloc.Lease, message int64) {
	t.Helper()

	if got, err := s.db.PutPendingCompletion(t.Context(), state.PendingCompletion{
		Tier: s.own, RequestID: statesRequest, RunID: 7, Result: "Succeeded", MessageID: message, JobID: "job-" + lease.ID,
		LeaseID: lease.ID, LeaseEpoch: lease.Epoch, LeaseNode: lease.Node, Outcome: string(alloc.PhaseDone),
	}); err != nil || got != state.PendingCompletionActionable {
		t.Fatalf("handed over: %v, %v", got, err)
	}
	s.l.handedOver(lease.ID)
}

// A HANDOVER IS OF ONE LEASE, and takes up nothing else its request has. What was kept for that lease with
// no completion of its own takes the handed one's.
func TestAHandoverTakesUpItsLeaseAlone(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	first := s.open(t, s.own, "host-1", statesRequest)
	second := s.open(t, s.own, "host-2", statesRequest)
	s.handsOver(t, first, 3)
	s.handsOver(t, second, 4)
	delete(s.l.adopt, first.ID)
	s.l.keepWork(workID(second.ID), &pendingCleanup{job: dispatch.Job{RequestID: statesRequest}, lease: second,
		outcome: alloc.PhaseFailed})
	s.l.adoptHanded(t.Context())

	if got := s.kept(); !slices.Equal(got, []workID{workID(second.ID)}) {
		t.Fatalf("took up %q, want %s alone", got, second.ID)
	}
	entry := s.l.work(workID(second.ID))
	if entry.job.RunnerName != provider.InstanceName(second.ID) || entry.job.CompletionID != 4 ||
		entry.job.Result != "Succeeded" || entry.lease != second || entry.outcome != alloc.PhaseFailed {
		t.Errorf("kept as %+v, want the handed completion on the lease held", entry)
	}
	if len(s.l.adopt) != 0 {
		t.Errorf("it would take up %v again on every pass", s.l.adopt)
	}
}

// A NOTICE THAT ARRIVES WHILE THE LEDGER IS READ IS OF A ROW THE READ DID NOT SEE, and one whose read
// failed was not taken up: each waits for the next pass, never for the next start.
func TestNoHandoverNoticeIsLost(t *testing.T) {
	t.Parallel()

	for _, unread := range []bool{false, true} {
		s := newCompletionStates(t)
		first := s.open(t, s.own, "host-1", statesRequest)
		second := s.open(t, s.own, "host-2", statesRequest)
		ledger := &noticing{DB: s.db, during: func() { s.handsOver(t, second, 4) }}
		if unread {
			ledger.err = errors.New("the ledger did not answer")
		}
		s.l.completionStore = ledger
		s.handsOver(t, first, 3)
		s.l.adoptHanded(t.Context())
		want := []workID{workID(first.ID)}
		if unread {
			want = []workID{}
		}
		if got := s.kept(); !slices.Equal(got, want) {
			t.Errorf("unread %t: the first pass took up %q, want %q", unread, got, want)
		}
		ledger.err = nil
		s.l.adoptHanded(t.Context())
		if got := s.kept(); len(got) != 2 {
			t.Errorf("unread %t: took up %+v, want both", unread, got)
		}
	}
}

// asking stands in for GitHub, with something else happening while it is asked.
type asking struct {
	RunnerRegistry
	during func()
}

func (a *asking) RemoveRunner(ctx context.Context, id int64, name string) (int64, error) {
	if a.during != nil {
		during := a.during
		a.during = nil
		during()
	}

	return a.RunnerRegistry.RemoveRunner(ctx, id, name)
}

// WORK THAT ENDED WHILE GITHUB WAS ASKED is not kept again by the completion that asked: its lease is over
// and nothing would ever end what was kept.
func TestWorkEndedWhileGitHubWasAskedIsNotKeptAgain(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	job := finishedJob(lease, "Succeeded")
	// ONE ASKED ABOUT AGAIN, whose lease could not be read and whose runner GitHub was not asked to remove.
	s.l.askAgain(workID(lease.ID), job)
	registry := &asking{RunnerRegistry: s.registry, during: func() {
		s.end(t, lease)
		s.l.complete(t.Context(), job)
	}}
	s.l.registry = registry

	if !s.l.parkCompletion(t.Context(), job) {
		t.Error("the completion was not dealt with")
	}
	if registry.during != nil {
		t.Fatal("GitHub was not asked, so nothing ended meanwhile")
	}
	if got := s.kept(); len(got) != 0 {
		t.Errorf("kept %+v, want nothing", got)
	}
}

// A COMPLETION GITHUB GAVE NO RESULT FOR STILL HAS A LEASE TO END, tried again after a refusal and after a
// restart, and never with a result of billet's making.
func TestACompletionWithNoResultIsStillEnded(t *testing.T) {
	t.Parallel()

	for _, restarted := range []bool{false, true} {
		s := newCompletionStates(t)
		finished := s.open(t, s.own, "host-1", statesRequest)
		held := s.open(t, s.own, "host-2", statesRequest)
		s.holds(held)
		s.answer = errors.New("the node is away")
		s.delivers(t, finishedJob(finished, ""))
		s.want(t, "refused", s.asked, true, finished, held)
		s.answer, s.asked = nil, nil
		if restarted {
			s.restart(t)
		}
		s.due()
		s.settle(t)
		s.want(t, "answered", []string{endOf(finished.ID, "host-1", alloc.PhaseDone, "")}, false, held)
	}
}

// retiring stands in for the ledger, with something else happening while a tombstone is written.
type retiring struct {
	*state.DB
	during func()
}

func (r *retiring) RetirePendingCompletion(ctx context.Context, tier string, request int64, lease string,
) (bool, error) {
	if r.during != nil {
		during := r.during
		r.during = nil
		during()
	}

	return r.DB.RetirePendingCompletion(ctx, tier, request, lease)
}

// A STOP GOES BY WHAT IT READ WHILE NOTHING COULD CHANGE IT, though an attempt that outlasted the wait for
// it is still writing.
func TestAStopReadsWhatItKeptOnce(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	job := finishedJob(lease, "Succeeded")
	job.CompletionID = 5
	entry := &pendingCleanup{job: job, lease: lease, outcome: alloc.PhaseDone, releaseOnly: true}
	s.l.keepWork(workID(lease.ID), entry)
	s.l.keepWork(workID("over"), &pendingCleanup{job: dispatch.Job{RequestID: 5, CompletionID: 4, Result: "Succeeded"},
		retireOnly: true})
	s.l.completionStore = &retiring{DB: s.db, during: func() {
		s.l.mu.Lock()
		defer s.l.mu.Unlock()
		entry.lease, entry.job, entry.releaseOnly = nil, dispatch.Job{}, false
	}}

	s.l.releaseAll(t.Context(), nil)
	if open := s.openIDs(t); len(open) != 0 {
		t.Errorf("left open %q, want the lease whose machine is gone given back", open)
	}
}

// TWO OWED LEASES OF ONE REQUEST GET TWO ANSWERS AT A STOP, and only the one whose machine is gone is
// given back.
func TestAStopTakesEachLeasesOwnAnswer(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	gone := s.owedOn(t, "host-1", "Failed", 5)
	refused := s.owedOn(t, "host-2", "Succeeded", 6)
	s.answers = map[string]error{refused.ID: errors.New("the node refused it")}
	s.due()
	s.l.releaseAll(t.Context(), s.l.destroyAll(t.Context(), false, nil))

	if right := slices.Equal(s.openIDs(t), []string{refused.ID}) && s.sentBoth(
		endOf(gone.ID, "host-1", alloc.PhaseDone, "Failed"),
		endOf(refused.ID, "host-2", alloc.PhaseDone, "Succeeded")); !right {
		t.Errorf("sent %q, gone %s refused %s, open %q", s.asked, gone.ID, refused.ID, s.openIDs(t))
	}
}

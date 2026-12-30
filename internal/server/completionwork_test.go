package server

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

// keeps has work owed for a lease.
func (s *completionStates) keeps(lease *alloc.Lease, entry *pendingCleanup) *pendingCleanup {
	s.l.mu.Lock()
	defer s.l.mu.Unlock()

	s.l.keepWork(workID(lease.ID), entry)

	return entry
}

// refuses has the ledger refuse one kind of write to a table.
func (s *completionStates) refuses(t *testing.T, write, table string) {
	t.Helper()

	if err := refuseWrites(s.db, write, table); err != nil {
		t.Fatal(err)
	}
}

func (s *completionStates) allows(t *testing.T, table string) {
	t.Helper()

	if err := allowWrites(s.db, table); err != nil {
		t.Fatal(err)
	}
}

func (s *completionStates) endedAs(t *testing.T, lease *alloc.Lease, want alloc.Phase) {
	t.Helper()

	if got, err := s.a.HistoryOutcome(t.Context(), lease.ID); err != nil || got != string(want) {
		t.Errorf("the lease is on record as %q, %v, want %q", got, err, want)
	}
}

func recordedCompletion(on *alloc.Lease, result string) dispatch.Job {
	job := finishedJob(on, result)
	job.CompletionID = 5

	return job
}

// A FORCE THAT ENDED A LEASE LEAVES NOTHING OWED FOR IT, which would be tried again for ever.
func TestAForcedLeasesWorkIsForgotten(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.keeps(lease, &pendingCleanup{job: dispatch.Job{RequestID: statesRequest}, lease: lease, outcome: alloc.PhaseFailed})
	f := &forceFixture{a: s.a, db: s.db, l: s.l, tier: s.own}
	recorded := f.request(t, targetFor(lease, s.own, statesRequest))

	s.l.forceDestroy(t.Context())

	targets, err := s.a.ForceTargets(t.Context(), recorded.Generation)
	if err != nil || len(targets) != 1 || targets[0].State != state.ForceTargetDestroyed {
		t.Fatalf("the force is recorded as %+v, %v, want it done", targets, err)
	}
	if got := s.kept(); len(got) != 0 {
		t.Errorf("kept %+v, want nothing", got)
	}
}

// A HELD LEASE WHOSE DESTROY FAILED AND WHICH CANNOT BE READ AFTER IT is not recorded as destroyed.
func TestAForceThatCannotReadItsLeaseAfterwardsFailed(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.holds(lease)
	f := &forceFixture{a: s.a, db: s.db, l: s.l, tier: s.own}
	recorded := f.request(t, targetFor(lease, s.own, statesRequest))
	s.answer = errors.New("the node is away")
	s.during = func() {
		s.during = nil
		if err := execAll(s.db, `ALTER TABLE leases RENAME TO leases_away`); err != nil {
			t.Error(err)
		}
	}

	s.l.forceDestroy(t.Context())

	if len(s.asked) == 0 {
		t.Fatal("no destroy was sent, so this proves nothing")
	}
	targets, err := s.a.ForceTargets(t.Context(), recorded.Generation)
	if err != nil || len(targets) != 1 || targets[0].State != state.ForceTargetFailed || targets[0].Detail == forceHeldDetail {
		t.Errorf("the force is recorded as %+v, %v, want it failed, and not for a node's custody", targets, err)
	}
}

// A PROMISE FOR ANOTHER LEASE WITH THE REQUEST IS NOT FORGOTTEN with this one's backing.
func TestAnotherLeasesPromiseIsNotForgotten(t *testing.T) {
	t.Parallel()

	for _, own := range []bool{false, true} {
		l := NewListener(nil, "linux", &fakeSession{})
		l.acquiring[7] = &promise{lease: &alloc.Lease{ID: "mine"}}
		id := workID("another")
		if own {
			id = "mine"
		}

		l.mu.Lock()
		l.forgetBacking(id, 7)
		l.mu.Unlock()

		if forgotten := l.acquiring[7] == nil; forgotten != own || (l.backingLostNow() != 0) != own {
			t.Errorf("asked of its own lease %t: forgotten %t, lost %d", own, forgotten, l.backingLostNow())
		}
	}
}

// WORK THAT WENT BEFORE ITS ATTEMPT BEGAN is no attempt.
func TestAnAttemptAtWorkThatIsGoneDoesNothing(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	s.l.startAttempts(t.Context(), []workID{"gone"})
	s.l.attempts.Wait()
	s.l.attempt(t.Context(), "gone")

	if len(s.asked) != 0 || len(s.kept()) != 0 {
		t.Errorf("sent %q and kept %+v, want nothing", s.asked, s.kept())
	}
}

// NOTHING IS SETTLED UNTIL THE ROOM IS GIVEN BACK, and nothing is sent again for it: its machine is gone.
func TestARefusedReleaseSettlesNothing(t *testing.T) {
	t.Parallel()

	for name, again := range map[string]func(*completionStates, dispatch.Job){
		"on the cleanup loop": func(s *completionStates, job dispatch.Job) {
			s.l.attempt(t.Context(), workID(namedLease(job)))
		},
		"as its completion is handled": func(s *completionStates, job dispatch.Job) { s.l.complete(t.Context(), job) },
	} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		job := recordedCompletion(lease, "Succeeded")
		if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
			t.Fatal(err)
		}
		s.keeps(lease, &pendingCleanup{job: job, lease: lease, outcome: alloc.PhaseDone, releaseOnly: true})
		s.refuses(t, "UPDATE", "leases")

		again(s, job)
		s.want(t, name+", refused", nil, true, lease)

		s.allows(t, "leases")
		again(s, job)
		s.want(t, name+", given back", nil, false)
	}
}

// WHAT COULD NOT BE MADE DURABLE WAITS ITS TURN, its lease still charged.
func TestAReleaseThatCannotBeRecordedWaits(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	s.l.retryFirst, s.l.retryMax = time.Hour, time.Hour
	lease := s.open(t, s.own, "host-1", statesRequest)
	entry := s.keeps(lease, &pendingCleanup{job: recordedCompletion(lease, "Succeeded"), lease: lease, releaseOnly: true})
	s.refuses(t, "INSERT", "pending_completions")

	handled, settled := s.l.releaseParked(t.Context(), workID(lease.ID))

	if !handled || settled || entry.due(time.Now()) || !entry.releaseOnly {
		t.Errorf("handled %t and settled %t, kept as %+v, want it kept for later", handled, settled, entry)
	}
	if got := s.openIDs(t); len(got) != 1 {
		t.Errorf("open leases %q, want its own", got)
	}
}

// A RELEASE WITH NO LEASE TO NAME gives nothing back.
func TestAReleaseThatNamesNoLeaseIsNone(t *testing.T) {
	t.Parallel()

	l := NewListener(nil, "linux", &fakeSession{})
	l.keepWork("mine", &pendingCleanup{releaseOnly: true})
	if handled, settled := l.releaseParked(t.Context(), "mine"); handled || settled {
		t.Errorf("handled %t, settled %t, want neither", handled, settled)
	}
}

// A RELEASED LEASE'S RUNNER IS STILL OWED ITS ROW'S SETTLING, unless its launch registered none.
func TestAReleaseKeepsItsRunnersRowOwed(t *testing.T) {
	t.Parallel()

	for _, none := range []bool{false, true} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		entry := s.keeps(lease, &pendingCleanup{job: dispatch.Job{RequestID: statesRequest}, lease: lease,
			outcome: alloc.PhaseFailed, releaseOnly: true, registeredNone: none})

		if handled, settled := s.l.releaseParked(t.Context(), workID(lease.ID)); !handled || !settled {
			t.Fatalf("handled %t, settled %t, want both", handled, settled)
		}
		s.endedAs(t, lease, alloc.PhaseFailed)
		if kept := len(s.kept()) == 1; kept == none || !none && (!entry.retireOnly || entry.releaseOnly || entry.lease != nil) {
			t.Errorf("registered none %t: kept %t as %+v", none, kept, entry)
		}
	}
}

// A COMPLETION WHOSE LEASE'S NODE CANNOT BE READ IS NOT RECORDED without one: GitHub's message waits.
func TestACompletionIsNotRecordedWithItsNodeUnread(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	unplaced := *lease
	unplaced.Node = ""
	s.holds(&unplaced)
	if err := execAll(s.db, `ALTER TABLE leases RENAME TO leases_away`); err != nil {
		t.Fatal(err)
	}

	_, err := s.l.recordCompletion(t.Context(), recordedCompletion(lease, "Succeeded"))

	if err == nil || !strings.Contains(err.Error(), "read which node") {
		t.Errorf("answered %v, want the failed read", err)
	}
	s.noneOnRecord(t, "with its node unread")
}

// EVERY WAY WORK IS KEPT TAKES THE COMPLETION IT IS KEPT FOR, and the outcome it is given.
func TestKeptWorkKnowsItsCompletion(t *testing.T) {
	t.Parallel()

	for name, park := range map[string]func(*Listener, dispatch.Job, *alloc.Lease){
		"to release":  func(l *Listener, job dispatch.Job, on *alloc.Lease) { l.parkReleaseOnly(job, on, alloc.PhaseFailed) },
		"unreachable": func(l *Listener, job dispatch.Job, on *alloc.Lease) { l.parkUnreachable(job, on, alloc.PhaseFailed) },
		"in custody": func(l *Listener, job dispatch.Job, on *alloc.Lease) {
			l.parkInCustody(job, on, alloc.PhaseFailed, true)
		},
		"its row to end": func(l *Listener, job dispatch.Job, on *alloc.Lease) { l.parkRetirement(workID(on.ID), job) },
	} {
		l := NewListener(nil, "linux", &fakeSession{})
		lease := &alloc.Lease{ID: "mine", Node: "host-1"}
		entry := &pendingCleanup{job: dispatch.Job{RequestID: statesRequest}}
		l.keepWork("mine", entry)

		park(l, finishedJob(lease, "Failed"), lease)

		if entry.job.Result != "Failed" {
			t.Errorf("%s: kept %+v, want the completion", name, entry.job)
		}
		if !entry.retireOnly && (entry.outcome != alloc.PhaseFailed || entry.lease != lease) {
			t.Errorf("%s: kept as %q for %+v", name, entry.outcome, entry.lease)
		}
	}
}

// A COMPLETION IS KEPT FOR ITS NODE'S CUSTODY only with a result and a lease to ask about later.
func TestOnlyACompletionThatNamesItsLeaseIsKeptInCustody(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := &alloc.Lease{ID: "mine"}
	done, unledgered := finishedJob(lease, "Failed"), NewListener(nil, "linux", &fakeSession{})
	for name, tc := range map[string]struct {
		l     *Listener
		job   dispatch.Job
		lease *alloc.Lease
		keeps bool
	}{
		"its own":      {s.l, done, lease, true},
		"no ledger":    {unledgered, done, lease, false},
		"no result":    {s.l, dispatch.Job{RequestID: 7}, lease, false},
		"no lease":     {s.l, done, nil, false},
		"none it says": {s.l, done, &alloc.Lease{}, false},
	} {
		if got := tc.l.keepsInCustody(tc.job, tc.lease); got != tc.keeps {
			t.Errorf("%s: kept %t, want %t", name, got, tc.keeps)
		}
	}
}

// A TEARDOWN IS TIMED ONCE, to when its node took the machine over, and only one parked is.
func TestATeardownsTimeEndsWhereItsNodeTookItOver(t *testing.T) {
	t.Parallel()

	for _, parked := range []bool{false, true} {
		told := &recordedTimings{}
		l := NewListener(nil, "linux", &fakeSession{})
		l.timings = &ListenerTimings{}
		l.timings.Observe(told)
		lease := &alloc.Lease{ID: "mine", Node: "host-1"}
		entry := &pendingCleanup{}
		if parked {
			entry.parkedAt = time.Now().Add(-time.Minute)
		}
		l.keepWork("mine", entry)

		l.parkInCustody(finishedJob(lease, "Failed"), lease, alloc.PhaseDone, true)
		l.parkInCustody(finishedJob(lease, "Failed"), lease, alloc.PhaseDone, true)

		if want := map[bool]int{true: 1}[parked]; len(told.teardown) != want {
			t.Errorf("parked %t: timed %v, want %d", parked, told.teardown, want)
		}
	}
}

// ONLY A NODE THAT HAS NOT ANSWERED IS ASKED AGAIN AT ONCE, and only the first time it is found to hold the lease.
func TestOnlyAnUnansweredCustodyIsAskedAtOnce(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		answered, already bool
		want              time.Duration
	}{
		"not answered":       {want: time.Second},
		"answered":           {answered: true, want: 16 * time.Second},
		"not answered again": {already: true, want: 16 * time.Second},
	} {
		l := NewListener(nil, "linux", &fakeSession{}, WithCleanupRetryPacing(time.Second, time.Hour))
		lease := &alloc.Lease{ID: "mine", Node: "host-1"}
		entry := &pendingCleanup{wait: 8 * time.Second, inCustody: tc.already}
		l.keepWork("mine", entry)

		l.parkInCustody(finishedJob(lease, "Failed"), lease, alloc.PhaseDone, tc.answered)

		if entry.wait != tc.want {
			t.Errorf("%s: asked again after %s, want %s", name, entry.wait, tc.want)
		}
	}
}

// WORK SETTLED WITHOUT ITS COMPLETION KEEPS ITS RUNNER'S ROW until GitHub has the message: told again, the
// completion must still find the lease. And a row that could not be settled keeps the work.
func TestARunnersRowOutlivesWorkSettledWithoutItsCompletion(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.journal(t, lease, "")
	id, job := workID(lease.ID), dispatch.Job{RequestID: statesRequest}
	s.refuses(t, "UPDATE", "pool_runners")

	s.l.settleCompletion(t.Context(), id, job)
	if entry := s.l.work(id); entry == nil || !entry.retireOnly {
		t.Errorf("with its row refused, kept %+v, want the row still owed", entry)
	}

	s.allows(t, "pool_runners")
	s.settle(t)
	if got := s.kept(); len(got) != 0 {
		t.Errorf("kept %+v, want nothing", got)
	}
	if row, err := s.a.PoolRunnerByLease(t.Context(), lease.ID); err != nil || row.Status != alloc.PoolRunnerRetired {
		t.Errorf("its runner's row reads %+v, %v, want it retired and kept", row, err)
	}
}

// A NODE'S CUSTODY OF WORK WITH NO COMPLETION is given up here, but not the runner's row it could not settle.
func TestCustodyOfUnfinishedWorkKeepsItsRow(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.journal(t, lease, "")
	s.holds(lease)
	s.answer = dispatch.ErrCustody
	s.refuses(t, "UPDATE", "pool_runners")
	id := workID(lease.ID)

	s.l.completeWork(t.Context(), id, dispatch.Job{RequestID: statesRequest})

	if len(s.asked) != 1 {
		t.Fatalf("sent %q, want one destroy", s.asked)
	}
	if entry := s.l.work(id); entry == nil || !entry.retireOnly {
		t.Errorf("kept %+v, want its row still owed", entry)
	}
	if held := s.holding(); held != "" {
		t.Errorf("%s is still renewed here beside its node", held)
	}
}

// A RESTORED COMPLETION KEEPS THE OUTCOME IT WAS RECORDED WITH.
func TestARestoredCompletionKeepsItsOutcome(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	job := recordedCompletion(lease, "Failed")
	s.keeps(lease, &pendingCleanup{job: job, lease: lease, outcome: alloc.PhaseFailed, releaseOnly: true})
	if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
		t.Fatal(err)
	}

	s.restart(t)
	s.settle(t)

	s.want(t, "restored", nil, false)
	s.endedAs(t, lease, alloc.PhaseFailed)
}

// WHAT WAS PARKED WITH AN OUTCOME ENDS WITH IT, though this listener holds the lease no longer.
func TestParkedWorkEndsWithItsOutcome(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.keeps(lease, &pendingCleanup{job: dispatch.Job{RequestID: statesRequest}, lease: lease, outcome: alloc.PhaseFailed})

	s.settle(t)

	s.want(t, "ended", []string{endOf(lease.ID, "host-1", alloc.PhaseFailed, "")}, false)
	s.endedAs(t, lease, alloc.PhaseFailed)
}

// A DESTROY THAT FAILED IS TRIED AGAIN where the completion is GitHub's or the lease is held here.
func TestAFailedDestroyIsKeptForWhatCanBeAskedAgain(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ delivered, held, kept bool }{
		"GitHub's":          {delivered: true, kept: true},
		"held":              {held: true, kept: true},
		"neither":           {},
		"GitHub's and held": {delivered: true, held: true, kept: true},
	} {
		s := newCompletionStates(t)
		s.answer = errors.New("the node is away")
		lease := s.open(t, s.own, "host-1", statesRequest)
		job := dispatch.Job{RequestID: statesRequest, RunnerName: provider.InstanceName(lease.ID)}
		if tc.delivered {
			job = recordedCompletion(lease, "Succeeded")
		}
		if tc.held {
			s.holds(lease)
		}

		s.l.complete(t.Context(), job)

		if len(s.asked) != 1 {
			t.Fatalf("%s: sent %q, want one destroy", name, s.asked)
		}
		if kept := len(s.kept()) == 1; kept != tc.kept {
			t.Errorf("%s: kept %t, want %t", name, kept, tc.kept)
		}
	}
}

// A MESSAGE WITH NO RESULT STILL SAYS THE JOB ENDED, so its completion is parked though nothing is held.
func TestACompletionWithNoResultIsParked(t *testing.T) {
	t.Parallel()

	for _, delivered := range []bool{false, true} {
		s := newCompletionStates(t)
		job := finishedJob(s.open(t, s.own, "host-1", statesRequest), "")
		if delivered {
			job.CompletionID = 5
		}
		if parked := s.l.parkCompletion(t.Context(), job); parked != delivered || (len(s.kept()) == 1) != delivered {
			t.Errorf("GitHub's %t: parked %t, kept %+v", delivered, parked, s.kept())
		}
	}
}

// THE LEASE A COMPLETION RELEASES is the one its work names, or the one held where its work names none.
func TestACompletionReleasesTheHeldLeaseWhereItsWorkNamesNone(t *testing.T) {
	t.Parallel()

	l := NewListener(nil, "linux", &fakeSession{})
	held := &alloc.Lease{ID: "mine", Node: "host-1"}
	l.running[7] = held
	l.keepWork("mine", &pendingCleanup{outcome: alloc.PhaseFailed})
	if lease, outcome, only := l.completionRelease("mine", 7); lease != held || outcome != alloc.PhaseDone || only {
		t.Errorf("releases %+v as %q (%t), want the held one as done", lease, outcome, only)
	}
}

// A FINISHED JOB ITS NODE WAS ASKED TO STOP IS NOT HELD THEN for someone to look at.
func TestAJobAlreadyAskedToStopIsNotHeld(t *testing.T) {
	t.Parallel()

	for _, asked := range []bool{false, true} {
		s := newCompletionStates(t)
		s.l.holdOnFailure = time.Hour
		lease := s.open(t, s.own, "host-1", statesRequest)
		job := recordedCompletion(lease, "Failed")
		s.keeps(lease, &pendingCleanup{job: job, lease: lease, outcome: alloc.PhaseDone, inCustody: asked})

		s.l.complete(t.Context(), job)

		if sent := len(s.asked) == 1; sent != asked {
			t.Errorf("already asked %t: sent %q", asked, s.asked)
		}
	}
}

// A RUNNER'S NAME IS CHANGED TO ITS LEASE'S ONLY FOR A COMPLETION, by which it says what it ends.
func TestOnlyACompletionIsGivenItsLeasesName(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	if err := s.a.RegisterPoolRunner(t.Context(), alloc.PoolRunner{LeaseID: lease.ID, Tier: s.own,
		LaunchRequestID: statesRequest, RunnerName: "as-github-answered"}); err != nil {
		t.Fatal(err)
	}
	for mode, want := range map[jobResolution]string{resolveCompletion: provider.InstanceName(lease.ID),
		resolveCommitment: "as-github-answered"} {
		got, err := s.l.resolveActualJob(t.Context(), dispatch.Job{RequestID: statesRequest,
			RunnerName: "as-github-answered"}, mode, nil)
		if err != nil || got.cleanup.RunnerName != want {
			t.Errorf("mode %v: named %q, %v, want %q", mode, got.cleanup.RunnerName, err, want)
		}
	}
}

// WHERE A LEASE'S RUNNER IS REGISTERED IS NOT GUESSED: a read that failed is an error, and only a runner the
// ledger has no row or registration of is asked for by its lease's name.
func TestALeasesRunnerUnreadIsAnError(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	s.l.registries = func(string) RunnerRegistry { return s.registry }
	lease := s.open(t, s.own, "host-1", statesRequest)

	if got, err := s.l.runnerOf(t.Context(), lease); err != nil || got.RunnerName != provider.InstanceName(lease.ID) {
		t.Errorf("with no row: %+v, %v, want it by its lease's name", got, err)
	}
	if _, err := s.l.runnerOf(t.Context(), &alloc.Lease{ID: "gone"}); err != nil {
		t.Errorf("with no lease on record: %v, want it by its lease's name", err)
	}
	s.journal(t, lease, "")
	for _, table := range []string{"leases", "pool_runners"} {
		if err := execAll(s.db, `ALTER TABLE `+table+` RENAME TO `+table+`_away`); err != nil {
			t.Fatal(err)
		}
		if got, err := s.l.runnerOf(t.Context(), lease); err == nil {
			t.Errorf("with %s unread: %+v, want an error", table, got)
		}
		if err := execAll(s.db, `ALTER TABLE `+table+`_away RENAME TO `+table); err != nil {
			t.Fatal(err)
		}
	}
}

// A RETIREMENT IS DONE WHERE ITS LEASE IS OVER and its request another's by now, which nothing is sent for.
func TestARetirementOfALeaseThatIsOverIsDone(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.end(t, lease)
	other := s.open(t, s.own, "host-1", statesRequest)
	job := dispatch.Job{RequestID: statesRequest, RunnerName: provider.InstanceName(lease.ID)}

	if err := s.l.destroyRetired(t.Context(), job, lease); err != nil {
		t.Errorf("answered %v, want it done", err)
	}
	s.want(t, "after it", nil, false, other)
}

// AND NOT WHERE THE ASK FAILED, though its node had said the machine is gone.
func TestARetirementWhoseAskFailedIsNotDone(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	s.answer = errors.New("the node is busy")
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.l.provedGone(lease.ID)
	job := dispatch.Job{RequestID: statesRequest, RunnerName: provider.InstanceName(lease.ID)}

	if err := s.l.destroyRetired(t.Context(), job, lease); !errors.Is(err, s.answer) || len(s.asked) != 1 {
		t.Errorf("answered %v after %q, want the failure of the one ask", err, s.asked)
	}
}

// AN OPERATOR IS TOLD OF A LEASE ON NO NODE in words, not by a name left out.
func TestALeaseOnNoNodeIsSaidSo(t *testing.T) {
	t.Parallel()

	got := describeLeases([]alloc.OpenLease{{ID: "a", Tier: "linux", Phase: alloc.PhaseBusy, Node: "host-1"},
		{ID: "b", Tier: "linux", Phase: alloc.PhaseAssigned}})
	if want := "a (linux, busy, on host-1); b (linux, assigned, on no node yet)"; got != want {
		t.Errorf("said %q, want %q", got, want)
	}
}

// A LEASE THAT IS OVER IS LET GO OF WHOLE, the job known to run on it with it.
func TestALeaseLetGoOfForgetsItsJob(t *testing.T) {
	t.Parallel()

	l := NewListener(nil, "linux", &fakeSession{})
	l.running[7], l.runningJobs[7] = &alloc.Lease{ID: "mine"}, actualJobIdentity{job: "job-77"}

	l.dropRunning(8, "mine")
	l.dropRunning(7, "another")
	if len(l.running) != 1 || len(l.runningJobs) != 1 {
		t.Error("another lease's end let go of this one")
	}
	l.dropRunning(7, "mine")
	if len(l.running) != 0 || len(l.runningJobs) != 0 {
		t.Errorf("still has %+v and %+v", l.running, l.runningJobs)
	}
}

// A HOLD THAT ENDED IS NO LONGER WAITED FOR, though the destroy that follows it fails: a stop owes it.
func TestAnEndedHoldIsNotWaitedForAgain(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	s.answer = errors.New("the node is away")
	lease := s.open(t, s.own, "host-1", statesRequest)
	job := recordedCompletion(lease, "Failed")
	entry := s.keeps(lease, &pendingCleanup{job: job, lease: lease, held: true})

	s.l.complete(t.Context(), job)

	if len(s.asked) != 1 || entry.held || s.l.work(workID(lease.ID)) != entry {
		t.Errorf("sent %q, kept %+v, want it owed and not held", s.asked, entry)
	}
}

// A RELEASE REFUSED AFTER ITS DESTROY IS KEPT ON THE WORK ALREADY THERE, with when its teardown began.
func TestARefusedReleaseKeepsItsWork(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	job := recordedCompletion(lease, "Succeeded")
	entry := s.keeps(lease, &pendingCleanup{job: job, lease: lease, parkedAt: time.Now()})
	s.refuses(t, "UPDATE", "leases")

	s.l.complete(t.Context(), job)

	if len(s.asked) != 1 || s.l.work(workID(lease.ID)) != entry || !entry.releaseOnly || entry.parkedAt.IsZero() {
		t.Errorf("sent %q, kept %+v, want the same work left to release", s.asked, s.l.work(workID(lease.ID)))
	}
}

// ONLY ITS ROWS ARE LEFT TO SETTLE FOR A COMPLETION TOLD AGAIN THEN, which is done as it is told.
func TestACompletionToldAgainSettlesWhatIsLeft(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	job := recordedCompletion(lease, "Succeeded")
	if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	s.end(t, lease)
	s.keeps(lease, &pendingCleanup{job: job, retireOnly: true})

	s.l.complete(t.Context(), job)

	s.want(t, "told again", nil, false)
}

// A RUNNER ALREADY REMOVED FROM GITHUB IS NOT ASKED ABOUT AGAIN by its retirement: its name can be another's.
func TestARetirementRemovesARunnerOnce(t *testing.T) {
	t.Parallel()

	for _, removed := range []bool{false, true} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.keeps(lease, &pendingCleanup{job: dispatch.Job{RequestID: statesRequest}, deregistered: removed})

		if err := s.l.destroyRetired(t.Context(), dispatch.Job{RequestID: statesRequest}, lease); err != nil {
			t.Fatal(err)
		}
		if asked := len(s.registry.names) != 0; asked == removed {
			t.Errorf("removed before %t: GitHub was asked to remove %q", removed, s.registry.names)
		}
	}
}

// A LEASE THAT NEVER REACHED A NODE IS ENDED AS IT IS, and only one that could have a machine waits for its node.
func TestOnlyALeaseThatCouldHaveAMachineNeedsItsNode(t *testing.T) {
	t.Parallel()

	for phase, waits := range map[alloc.Phase]bool{alloc.PhaseCapacity: false, alloc.PhaseAssigned: false, alloc.PhaseBusy: true} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		if err := execAll(s.db, fmt.Sprintf(`UPDATE leases SET node = NULL, phase = '%s' WHERE id = '%s'`, phase, lease.ID)); err != nil {
			t.Fatal(err)
		}
		held := *lease
		held.Node = ""

		if got, err := s.l.placed(t.Context(), &held); errors.Is(err, errUnplaced) != waits || !waits && (err != nil || got != &held) {
			t.Errorf("%s: %+v, %v, want it to wait %t", phase, got, err, waits)
		}
	}
}

// A LEASE THAT COULD NOT BE READ IS NOT TAKEN FOR OVER where another has its request.
func TestALeaseUnreadBesideAnotherIsNotOver(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.open(t, s.own, "host-1", statesRequest)
	// WHO HAS THE REQUEST IS STILL READ, which asks for less than a lease does.
	if err := execAll(s.db, `ALTER TABLE leases RENAME COLUMN run_id TO run_id_away`); err != nil {
		t.Fatal(err)
	}

	err := s.l.endCompute(t.Context(), finishedJob(lease, "Succeeded"), lease, alloc.PhaseDone, dispatch.CacheAuthority{})

	if err == nil || errors.Is(err, errLeaseOver) || errors.Is(err, errSharedRequest) || len(s.asked) != 0 {
		t.Errorf("answered %v and sent %q, want the failed read and nothing sent", err, s.asked)
	}
}

// ONLY A COMPLETION THAT NAMES ANOTHER LEASE IS BESIDE THE ONE HELD.
func TestACompletionIsBesideOnlyAnotherLease(t *testing.T) {
	t.Parallel()

	l := NewListener(nil, "linux", &fakeSession{})
	mine, another := &alloc.Lease{ID: "mine"}, &alloc.Lease{ID: "another"}
	l.running[statesRequest] = mine
	for name, tc := range map[string]struct {
		job    dispatch.Job
		beside bool
	}{"its own": {finishedJob(mine, ""), false}, "another's": {finishedJob(another, ""), true}, "nobody's": {finishedJob(nil, ""), false}} {
		if got := l.besideAnother(tc.job); got != tc.beside {
			t.Errorf("%s: beside another %t, want %t", name, got, tc.beside)
		}
	}
	l.running[statesRequest] = &alloc.Lease{}
	if l.besideAnother(finishedJob(mine, "")) {
		t.Error("beside a lease with no id, which is no other lease")
	}
}

// A RUNNER IS REMOVED FROM GITHUB AS ITS COMPLETION IS PARKED, only once the ledger has it as going, and the
// work kept says whether that is done.
func TestAParkedCompletionSaysWhetherItsRunnerIsRemoved(t *testing.T) {
	t.Parallel()

	for _, refused := range []bool{false, true} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.journal(t, lease, "")
		s.l.askAgain(workID(lease.ID), dispatch.Job{RequestID: statesRequest})
		if refused {
			s.refuses(t, "UPDATE", "pool_runners")
		}

		if !s.l.parkCompletion(t.Context(), finishedJob(lease, "Succeeded")) {
			t.Fatal("the completion was not parked")
		}

		entry := s.l.work(workID(lease.ID))
		if entry == nil || entry.deregistered == refused || entry.parkedAt.IsZero() {
			t.Errorf("refused %t: kept %+v", refused, entry)
		}
		if asked := len(s.registry.names) == 1; asked == refused {
			t.Errorf("refused %t: GitHub was asked to remove %q", refused, s.registry.names)
		}
	}
}

// WORK KEPT WHILE GITHUB WAS ASKED IS TOLD OF THE COMPLETION that asked.
func TestWorkKeptWhileGitHubWasAskedIsToldOfItsCompletion(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	registry := &asking{RunnerRegistry: s.registry, during: func() {
		s.l.askAgain(workID(lease.ID), dispatch.Job{RequestID: statesRequest})
	}}
	s.l.registry = registry

	s.l.parkCompletion(t.Context(), recordedCompletion(lease, "Succeeded"))

	if entry := s.l.work(workID(lease.ID)); registry.during != nil || entry == nil || entry.job.Result != "Succeeded" {
		t.Errorf("kept %+v, want it to know of the completion", entry)
	}
	if !s.l.cleanupOwns(lease.ID) || s.l.cleanupOwns("another") {
		t.Error("the pool would retire the runner beside its completion, or leave another's")
	}
}

// A FORCE LEAVES A COMPLETION WHOSE LEASE IT DID NOT HOLD to be settled, or its row is owed until a restart.
func TestAForceLeavesACompletionToSettle(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	job := recordedCompletion(lease, "Failed")
	if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	s.keeps(lease, &pendingCleanup{job: job})
	f := &forceFixture{a: s.a, db: s.db, l: s.l, tier: s.own}
	f.request(t, targetFor(lease, s.own, statesRequest))

	s.l.forceDestroy(t.Context())
	s.want(t, "after the force", s.asked, true)
	s.settle(t)
	s.want(t, "once settled", s.asked, false)
}

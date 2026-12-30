package server

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

func (s *completionStates) silentOn(t *testing.T, words ...string) {
	t.Helper()

	for _, word := range words {
		if strings.Contains(s.log.String(), word) {
			t.Errorf("the log says %q:\n%s", word, s.log.String())
		}
	}
}

func (s *completionStates) unreadable(t *testing.T, table, column string) {
	t.Helper()

	if err := execAll(s.db, `ALTER TABLE `+table+` RENAME COLUMN `+column+` TO `+column+`_away`); err != nil {
		t.Fatal(err)
	}
}

func (s *completionStates) member(t *testing.T, lease *alloc.Lease) alloc.PoolRunner {
	t.Helper()

	member, err := s.a.PoolRunnerByLease(t.Context(), lease.ID)
	if err != nil {
		t.Fatal(err)
	}

	return member
}

// A DESTROY UNDER WAY IS THE CLEANUP LOOP'S, though nothing is kept for its lease.
func TestTheCleanupLoopOwnsWhatItIsDestroying(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	s.l.beginDestroy("mine")
	if !s.l.cleanupOwns("mine") || s.l.cleanupOwns("another") {
		t.Error("a pool pass would retire what is being destroyed, or leave another alone")
	}
}

// A FAILED FORCE NAMES A NODE'S CUSTODY only where a node holds the lease.
func TestAFailedForceNamesCustodyOnlyWhereThereIsSome(t *testing.T) {
	t.Parallel()

	for _, custody := range []bool{false, true} {
		s := newCompletionStates(t)
		s.answer = errors.New("the node is busy")
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.keeps(lease, &pendingCleanup{job: recordedCompletion(lease, "Failed"), lease: lease, inCustody: custody})
		f := &forceFixture{a: s.a, db: s.db, l: s.l, tier: s.own}
		recorded := f.request(t, targetFor(lease, s.own, statesRequest))

		s.l.forceDestroy(t.Context())

		targets, err := s.a.ForceTargets(t.Context(), recorded.Generation)
		if err != nil || len(targets) != 1 || targets[0].State != state.ForceTargetFailed ||
			(targets[0].Detail == forceHeldDetail) != custody {
			t.Errorf("custody %t: recorded as %+v, %v", custody, targets, err)
		}
	}
}

// A LEDGER THAT ANSWERED NOTHING IS SILENT, whatever it failed with; only a force under way is an answer.
func TestOnlyAForceUnderWayIsAnAnswer(t *testing.T) {
	t.Parallel()

	for err, answers := range map[error]bool{errors.New("the database is busy"): false, alloc.ErrForceRelease: true} {
		l := NewListener(newCompletionStates(t).a, "linux", &fakeSession{})
		l.renewed(&alloc.Lease{ID: "mine"}, err, time.Now(), true)
		if l.silence.answered != answers {
			t.Errorf("%v: answered %t, want %t", err, l.silence.answered, answers)
		}
	}
}

// A RETIREMENT WAITS FOR A COMPLETION'S OWN DESTROY once its hold has ended, never for work past its destroy.
func TestARetirementWaitsOnlyForADestroyStillOwed(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		entry *pendingCleanup
		waits bool
	}{
		"nothing kept":    {nil, false},
		"a destroy owed":  {&pendingCleanup{}, true},
		"a release alone": {&pendingCleanup{releaseOnly: true}, false},
		"a row alone":     {&pendingCleanup{retireOnly: true}, false},
	} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.journal(t, lease, "")
		if _, err := s.a.OpenLeaseHold(t.Context(), lease.ID, s.own, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.a.EndLeaseHold(t.Context(), lease.ID, alloc.HoldEndedByOperator); err != nil {
			t.Fatal(err)
		}
		if tc.entry != nil {
			s.keeps(lease, tc.entry)
		}
		if got := s.l.retirementHeld(t.Context(), s.member(t, lease)); got != tc.waits {
			t.Errorf("%s: waits %t, want %t", name, got, tc.waits)
		}
	}
}

// A RESTART MARKS THE COMPLETIONS A HOLD KEEPS, not one settled already, and one with no work is no work's.
func TestARestartMarksOnlyWhatAHoldKeeps(t *testing.T) {
	t.Parallel()

	for _, retired := range []bool{false, true} {
		s := newCompletionStates(t)
		lease, bare := s.open(t, s.own, "host-1", statesRequest), s.open(t, s.own, "host-1", statesRequest+1)
		for _, held := range []*alloc.Lease{lease, bare} {
			if _, err := s.a.OpenLeaseHold(t.Context(), held.ID, s.own, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		entry := s.keeps(lease, &pendingCleanup{})

		s.l.restoreHolds(t.Context(), []state.PendingCompletion{{LeaseID: bare.ID}, {LeaseID: lease.ID, Retired: retired}})

		if entry.held == retired || s.l.work(workID(bare.ID)) != nil {
			t.Errorf("settled %t: held %t, and kept %+v for the other", retired, entry.held, s.l.work(workID(bare.ID)))
		}
		s.l.notHeld(workID(lease.ID))
		s.l.notHeld(workID(bare.ID))
		if entry.held {
			t.Error("an ended hold still keeps its completion")
		}
	}
}

// A RELEASE THAT DID NOT LAND TAKES NO PLACE of what is already kept for its lease.
func TestAFailedReleaseLeavesWhatIsKept(t *testing.T) {
	t.Parallel()

	for _, kept := range []bool{false, true} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.holds(lease)
		var entry *pendingCleanup
		if kept {
			entry = s.keeps(lease, &pendingCleanup{job: recordedCompletion(lease, "Failed")})
		}
		s.refuses(t, "UPDATE", "leases")

		if _, err := s.l.launchSettled(t.Context(), lease, dispatch.Job{RequestID: statesRequest},
			errors.New("no room on the host")); err != nil {
			t.Fatal(err)
		}

		if got := s.l.work(workID(lease.ID)); got == nil || kept && got != entry || !kept && !got.releaseOnly {
			t.Errorf("kept before %t: now %+v", kept, got)
		}
	}
}

// WHAT A FAILED LAUNCH'S RUNNER BECAME IS READ AFTER ITS RETIREMENT, and unread is not unfinished.
func TestAFailedLaunchesRunnerUnreadAfterItsRetirement(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.journal(t, lease, "")
	s.during = func() { s.unreadable(t, "pool_runners", "job_id") }

	registered, err := s.l.settleFailedLaunch(t.Context(), lease)

	if !registered || err == nil || errors.Is(err, errRetirementUnfinished) || len(s.asked) != 1 {
		t.Errorf("answered %t, %v after %q, want the failed read", registered, err, s.asked)
	}
}

// A JOB THAT STARTED WHILE ITS RUNNER WAS BEING RETIRED IS KEPT, though its lease had left this listener.
func TestAFailedLaunchThatRunsAJobIsKept(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.journal(t, lease, "")
	s.l.provedGone(lease.ID)
	s.registry.busy[provider.InstanceName(lease.ID)] = true

	registered, err := s.l.settleFailedLaunch(t.Context(), lease)

	if !registered || err != nil || len(s.asked) != 0 {
		t.Errorf("answered %t, %v after %q, want the busy runner kept", registered, err, s.asked)
	}
	if s.holding() != lease.ID || s.l.isProvedGone(lease.ID) {
		t.Errorf("renews %q, proved gone %t; want its lease renewed again", s.holding(), s.l.isProvedGone(lease.ID))
	}
}

// A BUSY LAUNCH'S LEASE IS RENEWED BY ONE PARTY: here where the phase is this listener's and no newer lease
// has its request, and nowhere here once a node or the reaper has it.
func TestABusyLaunchsLeaseIsRenewedByOneParty(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		phase alloc.Phase
		held  string
		want  string
	}{
		"held already":              {"", "mine", "mine"},
		"held by a newer lease":     {"", "another", "another"},
		"in custody":                {alloc.PhaseCustody, "mine", ""},
		"in custody, held by newer": {alloc.PhaseCustody, "another", "another"},
		"in custody, held by none":  {alloc.PhaseCustody, "", ""},
		"over":                      {alloc.PhaseDone, "mine", "mine"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			lease, another := s.open(t, s.own, "host-1", statesRequest), s.open(t, s.own, "host-2", statesRequest)
			s.journal(t, lease, "")
			member := s.member(t, lease)
			ids := map[string]string{"mine": lease.ID, "another": another.ID}
			before := map[string]*alloc.Lease{"mine": lease, "another": another}[tc.held]
			if before != nil {
				s.holds(before)
				s.l.runningJobs[statesRequest] = actualJobIdentity{job: "job-77"}
				s.l.confirmed[before.ID] = time.Now()
			}
			s.l.adopted[lease.ID] = true
			switch tc.phase {
			case alloc.PhaseDone:
				s.end(t, lease)
			case alloc.PhaseCustody:
				if err := execAll(s.db, `UPDATE leases SET phase = 'custody' WHERE id = '`+lease.ID+`'`); err != nil {
					t.Fatal(err)
				}
			}

			if err := s.l.keepBusyLaunch(t.Context(), member); err != nil {
				t.Fatal(err)
			}

			if got := s.holding(); got != ids[tc.want] {
				t.Errorf("renews %q, want %s %q", got, tc.want, ids[tc.want])
			}
			renewed := name == "held already"
			if renewed {
				s.said(t, "renewed_here=true")
			} else {
				s.said(t, "renewed_here=false")
			}
			if s.l.adopted[lease.ID] == renewed {
				t.Errorf("counted as adopted %t beside renewed %t", s.l.adopted[lease.ID], renewed)
			}
			if before != nil {
				_, job := s.l.runningJobs[statesRequest]
				_, confirmed := s.l.confirmed[before.ID]
				if letGo := tc.want == ""; job == letGo || confirmed == letGo {
					t.Errorf("job kept %t and renewal kept %t, let go %t", job, confirmed, letGo)
				}
			}
		})
	}
}

// A FAILED LAUNCH IS ASKED ABOUT AGAIN whether or not its lease is still renewed here, and what its entry
// knew of a job stands.
func TestAFailedLaunchIsParked(t *testing.T) {
	t.Parallel()

	job := dispatch.Job{RequestID: statesRequest, JobID: "job-77"}
	for name, tc := range map[string]struct {
		entry *pendingCleanup
		want  string
	}{
		"nothing kept":          {nil, "job-77"},
		"kept with no job":      {&pendingCleanup{job: dispatch.Job{RequestID: statesRequest}}, "job-77"},
		"kept with a job named": {&pendingCleanup{job: dispatch.Job{RequestID: statesRequest, JobID: "job-78"}}, "job-78"},
	} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		if tc.entry != nil {
			s.keeps(lease, tc.entry)
		}

		s.l.parkFailedLaunch(job, lease, false)

		if got := s.l.work(workID(lease.ID)); got == nil || !got.launchUnsettled || got.job.JobID != tc.want {
			t.Errorf("%s: kept %+v, want it unsettled for %s", name, got, tc.want)
		}
	}
}

// A FAILED LAUNCH THE LEDGER WILL NOT ANSWER FOR BACKS OFF, asked by its retry or by its completion.
func TestAnUnreadFailedLaunchBacksOffEitherWay(t *testing.T) {
	t.Parallel()

	for _, completes := range []bool{false, true} {
		s := newCompletionStates(t)
		s.l.retryFirst, s.l.retryMax = time.Minute, time.Hour
		lease := s.open(t, s.own, "host-1", statesRequest)
		entry := s.keeps(lease, &pendingCleanup{job: dispatch.Job{RequestID: statesRequest}, lease: lease, launchUnsettled: true})
		s.unreadable(t, "pool_runners", "job_id")

		if completes {
			if !s.l.completesFailedLaunch(t.Context(), workID(lease.ID), recordedCompletion(lease, "Succeeded")) {
				t.Error("the attempt goes on with the launch still unread")
			}
			if entry.job.Result != "Succeeded" {
				t.Errorf("the completion was not kept: %+v", entry.job)
			}
		} else {
			s.l.retryFailedLaunch(t.Context(), workID(lease.ID), entry)
		}

		if entry.wait != time.Minute || !entry.launchUnsettled || len(s.asked) != 0 {
			t.Errorf("completion %t: waits %s, unsettled %t, sent %q", completes, entry.wait, entry.launchUnsettled, s.asked)
		}
	}
}

// ONLY A COMPLETION ANSWERS A FAILED LAUNCH'S QUESTION, and a job it names takes back that nothing ran.
func TestOnlyACompletionAnswersAFailedLaunch(t *testing.T) {
	t.Parallel()

	for _, ended := range []bool{false, true} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.journal(t, lease, "")
		s.l.provedGone(lease.ID)
		entry := s.keeps(lease, &pendingCleanup{job: dispatch.Job{RequestID: statesRequest}, lease: lease, launchUnsettled: true})
		job := dispatch.Job{RequestID: statesRequest}
		if ended {
			job = recordedCompletion(lease, "Succeeded")
		}

		if s.l.completesFailedLaunch(t.Context(), workID(lease.ID), job) {
			t.Error("its attempt is over with its machine still to end")
		}
		if entry.launchUnsettled == ended || s.l.isProvedGone(lease.ID) == ended {
			t.Errorf("a completion %t: unsettled %t, proved gone %t", ended, entry.launchUnsettled, s.l.isProvedGone(lease.ID))
		}
	}
}

// WORK KEPT ANEW WHILE A FAILED LAUNCH WAS RETIRED STANDS: what ends with the retry is what it was asked for.
func TestARetriedLaunchDropsOnlyItsOwnWork(t *testing.T) {
	t.Parallel()

	for _, replaced := range []bool{false, true} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.holds(lease)
		s.journal(t, lease, "")
		entry := s.keeps(lease, &pendingCleanup{job: dispatch.Job{RequestID: statesRequest}, lease: lease, launchUnsettled: true})
		if replaced {
			s.during = func() { s.keeps(lease, &pendingCleanup{job: dispatch.Job{RequestID: statesRequest}}) }
		}

		s.l.retryFailedLaunch(t.Context(), workID(lease.ID), entry)

		if got := s.l.work(workID(lease.ID)); (got != nil) != replaced || len(s.asked) != 1 {
			t.Errorf("replaced %t: kept %+v after %q", replaced, got, s.asked)
		}
	}
}

// A REQUEST'S LEASE IS FOUND wherever it is tracked, what is owed for it included.
func TestARequestsLeaseIsFoundWhereverItIs(t *testing.T) {
	t.Parallel()

	l := NewListener(nil, "linux", &fakeSession{})
	owed, promised, running := &alloc.Lease{ID: "owed"}, &alloc.Lease{ID: "promised"}, &alloc.Lease{ID: "running"}
	for _, want := range []*alloc.Lease{nil, owed, promised, running} {
		switch want {
		case owed:
			l.keepWork("owed", &pendingCleanup{job: dispatch.Job{RequestID: 7}, lease: owed})
		case promised:
			l.acquiring[7] = &promise{lease: promised}
		case running:
			l.running[7] = running
		}
		if got := l.leaseFor(7); got != want {
			t.Errorf("found %+v, want %+v", got, want)
		}
	}
}

// A PROMISE FOR AN ASSIGNMENT ALREADY COVERED IS GIVEN BACK, not kept for a job that needs no machine.
func TestACoveredAssignmentsPromiseIsGivenBack(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	job := dispatch.Job{RequestID: 5, RunID: 7, JobID: "job-5"}
	s.l.acquiring[5] = &promise{job: job, lease: lease, actual: actualJobIdentity{requests: []int64{5}, job: "job-5", run: 7}}

	if err := s.l.handle(t.Context(), &Message{MessageID: 5, Assigned: []dispatch.Job{job},
		Statistics: &Statistics{TotalAssignedJobs: 0}}); err != nil {
		t.Fatal(err)
	}

	if len(s.l.acquiring) != 0 || !slices.Contains(s.l.held, lease) {
		t.Errorf("still promised %+v, held %+v", s.l.acquiring, s.l.held)
	}
}

// AN ACKNOWLEDGEMENT THAT DID NOT LAND IS SAID, a tier's own and one it handed over.
func TestAnAcknowledgementThatDidNotLandIsSaid(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.journal(t, lease, "")
	s.handsOver(t, lease, 5)
	s.l.handed = map[int64][]handedCompletion{5: {{tier: s.own, request: statesRequest, lease: lease.ID}}}
	s.refuses(t, "UPDATE", "pending_completions")
	s.refuses(t, "UPDATE", "pool_runners")

	s.l.acknowledgeCompletions(t.Context(), &Message{MessageID: 5, Completed: []dispatch.Job{finishedJob(lease, "Succeeded")}})

	s.said(t, "a handed completion's acknowledgement", "a handed pool runner's acknowledgement",
		"a completion acknowledgement could not", "a pool runner acknowledgement could not")
}

// A CANCELLED JOB'S LINE SAYS WHETHER A RUNNER WAS LAUNCHED FOR IT, and a runner that is not billet's is named.
func TestACompletionThatEndsNothingIsSaid(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		entry resolvedJob
		want  string
	}{
		"a runner launched": {resolvedJob{job: dispatch.Job{Result: "canceled"}, launched: &alloc.PoolRunner{}}, "withdrawing the runner"},
		"none launched":     {resolvedJob{job: dispatch.Job{Result: "canceled"}}, "no machine is ended for it"},
		"another's runner":  {resolvedJob{job: dispatch.Job{Result: "canceled", RunnerName: "theirs"}}, "foreign_runner=theirs"},
	} {
		s := newCompletionStates(t)
		s.l.endsNothing(&tc.entry)
		if !strings.Contains(s.log.String(), tc.want) || strings.Count(s.log.String(), "\n") != 1 {
			t.Errorf("%s: said %q, want %q", name, s.log.String(), tc.want)
		}
	}
}

// A RETIREMENT LEAVES A MACHINE IN CUSTODY TO ITS COMPLETION, with its hold's row gone too.
func TestARetirementLeavesCustodyToItsCompletion(t *testing.T) {
	t.Parallel()

	for _, custody := range []bool{false, true} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.journal(t, lease, "")
		if custody {
			s.keeps(lease, &pendingCleanup{job: recordedCompletion(lease, "Failed"), lease: lease, inCustody: true})
		}

		s.l.retirePoolMember(t.Context(), s.member(t, lease))

		if asked := len(s.asked) + len(s.registry.names); (asked == 0) != custody {
			t.Errorf("custody %t: sent %q and asked GitHub of %q", custody, s.asked, s.registry.names)
		}
	}
}

// A RETIREMENT ITS COMPLETION TOOK OVER IS NO FAILURE to tell an operator of.
func TestARetirementItsCompletionTookOverIsNoFailure(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.journal(t, lease, "")
	member := s.member(t, lease)
	s.l.registry = &asking{RunnerRegistry: s.registry, during: func() {
		s.keeps(lease, &pendingCleanup{job: recordedCompletion(lease, "Succeeded")})
	}}

	s.l.retirePoolMember(t.Context(), member)

	if len(s.asked) != 0 || s.l.work(workID(lease.ID)) == nil {
		t.Errorf("sent %q, kept %+v; want the destroy left to the completion", s.asked, s.l.work(workID(lease.ID)))
	}
	s.silentOn(t, "level=ERROR")
}

// NOTHING HANDED OVER, NOTHING READ; and with nowhere to read it from, nothing done.
func TestAHandoverIsReadOnlyWhereThereIsOne(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	s.unreadable(t, "pending_completions", "job_event")
	s.l.adoptHanded(t.Context())
	s.silentOn(t, "could not read the completions handed")

	s.l.handedOver("mine")
	s.l.adoptHanded(t.Context())
	s.said(t, "could not read the completions handed")

	s.l.completionStore = nil
	s.l.adoptHanded(t.Context())
	if got := s.kept(); len(got) != 0 || !s.l.adopt["mine"] {
		t.Errorf("kept %q, still asked for %v", got, s.l.adopt)
	}
}

// A HANDED COMPLETION SETTLED ALREADY IS NOT TAKEN UP, and one that is brings its lease.
func TestASettledHandoverIsNotTakenUp(t *testing.T) {
	t.Parallel()

	for _, settled := range []bool{false, true} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.handsOver(t, lease, 5)
		if settled {
			if _, err := s.db.RetirePendingCompletion(t.Context(), s.own, statesRequest, lease.ID); err != nil {
				t.Fatal(err)
			}
		}

		s.l.adoptHanded(t.Context())

		entry := s.l.work(workID(lease.ID))
		if (entry == nil) != settled || entry != nil && (leaseIDOf(entry.lease) != lease.ID || entry.outcome != alloc.PhaseDone) {
			t.Errorf("settled %t: took up %+v", settled, entry)
		}
	}
}

// WHAT IS BEING DESTROYED IS NOT DESTROYED AGAIN BESIDE IT, held or owed, and is said; the pass marks its own.
func TestAnEndSkipsWhatIsBeingDestroyed(t *testing.T) {
	t.Parallel()

	for _, held := range []bool{false, true} {
		for _, underway := range []bool{false, true} {
			s := newCompletionStates(t)
			lease := s.open(t, s.own, "host-1", statesRequest)
			id := workID(lease.ID)
			if held {
				s.holds(lease)
			} else {
				s.keeps(lease, &pendingCleanup{job: recordedCompletion(lease, "Failed"), lease: lease})
			}
			if underway {
				s.l.beginDestroy(id)
			}
			marked := false
			s.during = func() {
				s.l.mu.Lock()
				defer s.l.mu.Unlock()
				marked = s.l.destroyUnderWay(id)
			}

			done := s.l.destroyAll(t.Context(), true, nil)

			if done[id] == underway || (len(s.asked) == 0) != underway || marked == underway || s.l.destroyUnderWay(id) != underway {
				t.Errorf("held %t, under way %t: done %v, sent %q, marked %t and after %t", held, underway, done, s.asked,
					marked, s.l.destroyUnderWay(id))
			}
			if underway {
				s.said(t, "a cleanup retry is still inside a destroy for it")
			}
			if held && s.l.work(id) != nil {
				t.Errorf("kept %+v beside the lease already held", s.l.work(id))
			}
		}
	}
}

// A FORCE ENDS TWO LEASES OF ONE REQUEST, one held and one owed.
func TestAnEndReachesBothLeasesOfARequest(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	held, owed := s.open(t, s.own, "host-1", statesRequest), s.open(t, s.own, "host-2", statesRequest)
	s.holds(held)
	s.keeps(owed, &pendingCleanup{job: recordedCompletion(owed, "Failed"), lease: owed})

	if done := s.l.destroyAll(t.Context(), true, nil); !done[workID(held.ID)] || !done[workID(owed.ID)] || len(s.asked) != 2 {
		t.Errorf("done %v after %q, want both", done, s.asked)
	}
}

// A HANDOFF LEAVES A RECORDED COMPLETION TO THE NEXT PROCESS, but a force waits for nobody and one kept
// nowhere durable is nobody else's.
func TestAHandoffLeavesOnlyWhatTheNextProcessFinds(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ force, unstored, asks bool }{
		"a handoff":            {false, false, false},
		"a force":              {true, false, true},
		"with nowhere to keep": {false, true, true},
	} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.keeps(lease, &pendingCleanup{job: recordedCompletion(lease, "Failed"), lease: lease})
		s.l.handingOff = true
		if tc.unstored {
			s.l.completionStore = nil
		}

		s.l.destroyAll(t.Context(), tc.force, nil)

		if (len(s.asked) != 0) != tc.asks {
			t.Errorf("%s: sent %q, want asked %t", name, s.asked, tc.asks)
		}
	}
}

// AN END ASKS NOTHING FOR A LEASE THAT IS OVER, or that could not be read.
func TestAnEndAsksNothingForALeaseItDoesNotKnow(t *testing.T) {
	t.Parallel()

	for _, over := range []bool{false, true} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.keeps(lease, &pendingCleanup{job: finishedJob(lease, "Failed")})
		if over {
			s.end(t, lease)
		} else {
			s.unreadable(t, "leases", "run_id")
		}

		done := s.l.destroyAll(t.Context(), false, nil)

		if len(s.asked)+len(s.registry.names) != 0 || done[workID(lease.ID)] || (s.l.work(workID(lease.ID)) == nil) != over {
			t.Errorf("over %t: sent %q, asked GitHub of %q, done %v, kept %+v", over, s.asked, s.registry.names, done,
				s.l.work(workID(lease.ID)))
		}
	}
}

// A NODE'S CUSTODY OF WORK WITH NO COMPLETION ENDS IT HERE at an end too, but for a row it could not settle.
func TestAnEndGivesUpWorkANodeHolds(t *testing.T) {
	t.Parallel()

	for _, refused := range []bool{false, true} {
		s := newCompletionStates(t)
		s.answer = dispatch.ErrCustody
		lease := s.open(t, s.own, "host-1", statesRequest)
		s.journal(t, lease, "")
		s.keeps(lease, &pendingCleanup{job: dispatch.Job{RequestID: statesRequest}, lease: lease})
		if refused {
			s.refuses(t, "UPDATE", "pool_runners")
		}

		s.l.destroyAll(t.Context(), false, nil)

		if entry := s.l.work(workID(lease.ID)); (entry != nil) != refused || refused && !entry.retireOnly || len(s.asked) != 1 {
			t.Errorf("row refused %t: kept %+v after %q", refused, entry, s.asked)
		}
		if row := s.member(t, lease); (row.Status == alloc.PoolRunnerRetired) == refused {
			t.Errorf("row refused %t: its runner reads %s", refused, row.Status)
		}
	}
}

// WHY A LEASE IS LEFT AT AN END IS SAID as it is: a launch still unread, a node that holds it, or neither.
func TestAnEndSaysWhyItLeavesALease(t *testing.T) {
	t.Parallel()

	unread, custody, neither := "leaving a failed launch's lease to its expiry", "to the node holding it",
		"its compute was not confirmed absent"
	for want, entry := range map[string]*pendingCleanup{
		unread: {launchUnsettled: true}, custody: {inCustody: true}, neither: {},
	} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		entry.job, entry.lease = dispatch.Job{RequestID: statesRequest}, lease
		s.keeps(lease, entry)

		s.l.releaseAll(t.Context(), nil)

		for _, line := range []string{unread, custody, neither} {
			if strings.Contains(s.log.String(), line) != (line == want) {
				t.Errorf("want %q alone, said:\n%s", want, s.log.String())
			}
		}
		if _, err := s.a.Lease(t.Context(), lease.ID); err != nil {
			t.Errorf("%s: its lease was given back: %v", want, err)
		}
	}
}

// A COMPLETION TOLD AGAIN FILLS IN WHAT THE FIRST LACKED, for the same job alone, and what is no completion
// fills in nothing.
func TestKeptWorkTakesOnlyItsOwnJobsCompletion(t *testing.T) {
	t.Parallel()

	first := dispatch.Job{RequestID: 7, JobID: "a", CompletionID: 5}
	for name, tc := range map[string]struct{ kept, told, want dispatch.Job }{
		"the same job": {first, dispatch.Job{RequestID: 7, JobID: "a", Result: "Succeeded"},
			dispatch.Job{RequestID: 7, JobID: "a", CompletionID: 5, Result: "Succeeded"}},
		"another job":   {first, dispatch.Job{RequestID: 7, JobID: "b", Result: "Failed"}, first},
		"no completion": {dispatch.Job{RequestID: 7}, dispatch.Job{RequestID: 8, JobID: "b"}, dispatch.Job{RequestID: 7}},
	} {
		entry := &pendingCleanup{job: tc.kept}
		entry.take(tc.told)
		if entry.job != tc.want {
			t.Errorf("%s: keeps %+v, want %+v", name, entry.job, tc.want)
		}
	}
}

// A NODE'S WORD THAT NOTHING RAN IS TAKEN BACK only by a completion of what a failed launch started.
func TestOnlyAFailedLaunchsCompletionTakesBackThatNothingRan(t *testing.T) {
	t.Parallel()

	for _, unsettled := range []bool{false, true} {
		l := NewListener(nil, "linux", &fakeSession{})
		l.provedGone("mine")
		l.toldOf(&pendingCleanup{launchUnsettled: unsettled, lease: &alloc.Lease{ID: "mine"}}, finishedJob(nil, "Failed"))
		l.toldOf(&pendingCleanup{launchUnsettled: true}, finishedJob(nil, "Failed"))
		if l.isProvedGone("mine") == unsettled {
			t.Errorf("unsettled %t: proved gone %t", unsettled, l.isProvedGone("mine"))
		}
	}
}

// A PROMISE WITH NO LEASE YET IS NO LEASE'S, and a hold let go of forgets the job it ran.
func TestAPromiseWithNoLeaseIsNobodys(t *testing.T) {
	t.Parallel()

	l := NewListener(nil, "linux", &fakeSession{})
	l.acquiring[7] = &promise{}
	if got := l.promiseFor("mine", 7); got != nil {
		t.Errorf("found %+v", got)
	}

	l.running[7], l.runningJobs[7] = &alloc.Lease{ID: "mine"}, actualJobIdentity{job: "a"}
	l.stopHolding("mine", 7)
	if len(l.running) != 0 || len(l.runningJobs) != 0 {
		t.Errorf("still holds %v and its job %v", l.running, l.runningJobs)
	}
}

// ONE COMMAND A REQUEST A NODE, whatever other command went out since.
func TestACommandStaysOutBesideAnother(t *testing.T) {
	t.Parallel()

	l := NewListener(nil, "linux", &fakeSession{})
	first, second := commandID{request: 7, node: "host-1"}, commandID{request: 7, node: "host-2"}
	if !l.sendCommand(first) || !l.sendCommand(second) || l.sendCommand(first) {
		t.Error("a command was sent again while it was out, or another node's was refused")
	}
	l.endCommand(first)
	if !l.sendCommand(first) || l.sendCommand(second) {
		t.Error("an ended command still blocks, or ended the other")
	}
}

// WORK THAT NAMES NO LEASE ENDS NONE where another open lease has its request, which a destroy by the request
// alone would reach.
func TestWorkWithNoLeaseEndsNoOther(t *testing.T) {
	t.Parallel()

	for _, lease := range []*alloc.Lease{nil, {}} {
		s := newCompletionStates(t)
		job := finishedJob(nil, "Failed")
		other := s.open(t, s.own, "host-1", statesRequest)
		if err := s.l.endCompute(t.Context(), job, lease, alloc.PhaseDone, dispatch.CacheAuthority{}); err != nil || len(s.asked) != 0 {
			t.Errorf("%+v beside another: %v after %q, want nothing asked", lease, err, s.asked)
		}

		s.end(t, other)
		for _, result := range []string{"", "Failed"} {
			job.Result = result
			if err := s.l.endCompute(t.Context(), job, lease, alloc.PhaseDone, dispatch.CacheAuthority{}); err != nil {
				t.Fatal(err)
			}
		}
		// WITH ITS RESULT, by which its caches are published, and by a plain destroy where there is none.
		if len(s.asked) != 2 || !slices.Equal(s.results, []string{"Failed"}) {
			t.Errorf("%+v alone: asked %q with results %q", lease, s.asked, s.results)
		}
	}
}

// AN OPERATOR IS TOLD WHICH LEASE has the request a machine was not ended for.
func TestASharedRequestNamesWhoHasIt(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease, other := s.open(t, s.own, "host-1", statesRequest), s.open(t, s.other, "host-1", statesRequest)

	err := s.l.endCompute(t.Context(), finishedJob(lease, "Failed"), lease, alloc.PhaseDone, dispatch.CacheAuthority{})

	if !errors.Is(err, errSharedRequest) || !strings.Contains(err.Error(), other.ID) || !strings.Contains(err.Error(), releaseAdvice) {
		t.Errorf("answered %v, want it to name %s", err, other.ID)
	}
}

// A HELD LEASE NEEDS NO SECOND READ for its runner to be removed from GitHub.
func TestAHeldLeasesRunnerIsRemovedWithTheLedgerUnread(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	s.journal(t, lease, "")
	s.holds(lease)
	s.unreadable(t, "leases", "run_id")

	if !s.l.deregisterBeforeParking(t.Context(), workID(lease.ID), finishedJob(lease, "Succeeded")) || len(s.registry.names) != 1 {
		t.Errorf("asked GitHub to remove %q, want the one runner", s.registry.names)
	}
}

// WORK ALREADY KEPT TAKES ITS COMPLETION with no store to record it in, and what is no completion records none.
func TestKeptWorkIsParkedWithNoStore(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	if got, err := s.l.recordCompletion(t.Context(), dispatch.Job{RequestID: statesRequest,
		RunnerName: provider.InstanceName(lease.ID)}); err != nil || got != state.PendingCompletionActionable || s.owed(t) != nil {
		t.Errorf("a job that has not ended: %v, %v, on record %+v", got, err, s.owed(t))
	}

	s.l.completionStore = nil
	if s.l.parkCompletion(t.Context(), finishedJob(lease, "Failed")) {
		t.Error("parked with nothing kept, held or stored")
	}
	s.keeps(lease, &pendingCleanup{})
	if !s.l.parkCompletion(t.Context(), finishedJob(lease, "Failed")) {
		t.Error("the work kept did not take its completion")
	}
}

// NOTHING OWED HAS NO OUTCOME, which would read as a job that is done.
func TestNothingOwedHasNoOutcome(t *testing.T) {
	t.Parallel()

	if lease, outcome, over := newCompletionStates(t).l.completionRelease("none", statesRequest); lease != nil || outcome != "" || over {
		t.Errorf("answered %+v as %q, %t", lease, outcome, over)
	}
}

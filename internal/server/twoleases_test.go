package server

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
)

// TWO LEASES WITH ONE REQUEST, which the ledger of an older release can hold: each has work of its own,
// and nothing done, failed or answered for one says anything of the other.

// owedOn is an open lease whose completion is recorded and whose machine is still there, since no node
// has answered yet.
func (s *completionStates) owedOn(t *testing.T, host, result string, message int64) *alloc.Lease {
	t.Helper()

	lease := s.open(t, s.own, host, statesRequest)
	s.owes(t, lease, result, message)

	return lease
}

func (s *completionStates) owes(t *testing.T, lease *alloc.Lease, result string, message int64) {
	t.Helper()

	answer := s.answer
	s.answer = errors.New("no node answers")
	s.deliversAs(t, message, finishedJob(lease, result))
	s.answer, s.asked = answer, nil
}

// sentBoth says whether each of two leases was asked for once, in whichever order.
func (s *completionStates) sentBoth(want ...string) bool {
	got := slices.Clone(s.asked)
	slices.Sort(got)
	slices.Sort(want)

	return slices.Equal(got, want)
}

func (s *completionStates) openIDs(t *testing.T) []string {
	t.Helper()

	open, err := s.a.OpenLeasesOfRequest(t.Context(), statesRequest)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(open))
	for i := range open {
		ids = append(ids, open[i].ID)
	}

	return ids
}

// EACH COMPLETION'S LEASE IS ENDED WITH ITS OWN RESULT, neither taking the other's place while both wait.
func TestTwoLeasesOfARequestAreEachEnded(t *testing.T) {
	t.Parallel()

	for _, restarted := range []bool{false, true} {
		t.Run(fmt.Sprintf("restarted %t", restarted), func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			first := s.owedOn(t, "host-1", "Failed", 5)
			second := s.owedOn(t, "host-2", "Succeeded", 6)
			if restarted {
				s.restart(t)
			}
			s.due()
			s.settle(t)

			if right := len(s.openIDs(t)) == 0 && s.sentBoth(
				endOf(first.ID, "host-1", alloc.PhaseDone, "Failed"),
				endOf(second.ID, "host-2", alloc.PhaseDone, "Succeeded")); !right {
				t.Errorf("restarted %t: sent %q, open %q", restarted, s.asked, s.openIDs(t))
			}
		})
	}
}

// ONLY THE LEASE WHOSE MACHINE IS GONE IS GIVEN BACK, though another came to hold its request meanwhile.
func TestAnEndReleasesTheLeaseItWasFor(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	finished := s.open(t, s.own, "host-1", statesRequest)
	other := s.open(t, s.own, "host-2", statesRequest)
	s.during = func() { s.holds(other) }
	s.delivers(t, finishedJob(finished, "Succeeded"))

	if len(s.asked) == 0 || s.asked[0] != endOf(finished.ID, "host-1", alloc.PhaseDone, "Succeeded") {
		t.Fatalf("sent %q, want the finished lease's destroy first", s.asked)
	}
	if right := slices.Equal(s.openIDs(t), []string{other.ID}) && s.holding() == other.ID; !right {
		t.Errorf("sent %q, finished %s other %s, open %q, held %q", s.asked, finished.ID, other.ID, s.openIDs(t),
			s.holding())
	}
}

// A FAILED LAUNCH'S ROOM IS GIVEN BACK though another lease with its request is still owed something:
// after a release that did not land, and after a ledger that could not say what it had registered.
func TestAFailedLaunchBesideAnothersWorkIsGivenBack(t *testing.T) {
	t.Parallel()

	for _, unread := range []bool{false, true} {
		t.Run(fmt.Sprintf("unread %t", unread), func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			owed := s.owedOn(t, "host-1", "Failed", 5)
			failed := s.open(t, s.own, "host-2", statesRequest)
			s.holds(failed)
			job := dispatch.Job{RequestID: statesRequest, RunID: 8, JobID: "job-78"}
			if unread {
				s.l.parkFailedLaunch(job, failed, false)
			} else {
				if err := refuseWrites(s.db, "UPDATE", "leases"); err != nil {
					t.Fatal(err)
				}
				if _, err := s.l.launchSettled(t.Context(), failed, job, errors.New("the host refused it")); err != nil {
					t.Fatal(err)
				}
				if err := allowWrites(s.db, "leases"); err != nil {
					t.Fatal(err)
				}
			}
			s.answer = errors.New("no node answers")
			s.due()
			s.settle(t)

			if right := slices.Equal(s.openIDs(t), []string{owed.ID}); !right {
				t.Errorf("unread %t: sent %q, owed %s failed %s, open %q", unread, s.asked, owed.ID, failed.ID, s.openIDs(t))
			}
		})
	}
}

// A STOP ENDS EACH, AND ONE ANSWER COUNTS FOR ONE: a machine nobody asked for is not proved gone by
// another's end, and the next start would give its room away.
func TestAStopAsksForEachLeaseOfARequest(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	owed := s.owedOn(t, "host-1", "Failed", 5)
	running := s.open(t, s.own, "host-2", statesRequest)
	s.holds(running)
	s.l.releaseAll(t.Context(), s.l.destroyAll(t.Context(), false, nil))

	if right := slices.Equal(s.openIDs(t), []string{running.ID}) &&
		s.sentBoth(endOf(owed.ID, "host-1", alloc.PhaseDone, "Failed")); !right {
		t.Errorf("sent %q, owed %s running %s, open %q", s.asked, owed.ID, running.ID, s.openIDs(t))
	}
}

// ANOTHER LEASE'S WORK DOES NOT KEEP A MEMBER, neither as held for its completion nor as the cleanup
// loop's own to end.
func TestAnothersWorkDoesNotKeepAMember(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	owed := s.owedOn(t, "host-1", "Failed", 5)
	member := s.open(t, s.own, "host-2", statesRequest)
	s.journal(t, member, "")
	row, err := s.a.PoolRunnerByLease(t.Context(), member.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.a.OpenLeaseHold(t.Context(), member.ID, s.own, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.a.EndLeaseHold(t.Context(), member.ID, "test"); err != nil {
		t.Fatal(err)
	}
	held := s.l.retirementHeld(t.Context(), row)

	if err := s.a.RetirePoolRunner(t.Context(), member.ID); err != nil {
		t.Fatal(err)
	}
	s.answer = nil
	if err := s.l.reconcilePool(t.Context(), 0); err != nil {
		t.Fatal(err)
	}

	if right := !held && slices.Equal(s.openIDs(t), []string{owed.ID}); !right {
		t.Errorf("held %t, sent %q, owed %s member %s, open %q", held, s.asked, owed.ID, member.ID, s.openIDs(t))
	}
}

// A REQUEST IS NOT USED AGAIN WHILE EITHER LEASE IS OWED ANYTHING: this one stays by request, whatever
// work is kept by.
func TestARequestStaysTakenWhileAnyLeaseIsOwed(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	s.owedOn(t, "host-1", "Failed", 5)

	for request, refused := range map[int64]bool{statesRequest + 1: false, statesRequest: true} {
		s.log.Reset()
		if _, _, err := s.l.assign(t.Context(), dispatch.Job{RequestID: request, RunID: 9, JobID: "job-79"}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(s.log.String(), "while its previous run's compute is still waiting") != refused {
			t.Errorf("a job with request %d: want it refused for what is owed %t, and the log says:\n%s", request, refused,
				s.log.String())
		}
	}
}

// TWO COMMANDS WITH ONE REQUEST ARE NEVER OUT TO ONE NODE, which could take either for the other, and one
// to each of two nodes is.
func TestOneCommandARequestIsOutToANode(t *testing.T) {
	t.Parallel()

	for _, host := range []string{"host-1", "host-2"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()

			s := newCompletionStates(t)
			first := s.open(t, s.own, "host-1", statesRequest)
			s.end(t, first)
			second := s.open(t, s.own, host, statesRequest)
			s.end(t, second)
			send := func(lease *alloc.Lease) error {
				return s.l.endCompute(t.Context(), finishedJob(lease, "Succeeded"), lease, alloc.PhaseDone,
					dispatch.CacheAuthority{})
			}

			var beside error
			s.during = func() {
				s.during = nil
				beside = send(second)
			}
			if err := send(first); err != nil {
				t.Fatal(err)
			}
			if same := host == "host-1"; errors.Is(beside, errSharedRequest) != same || (len(s.asked) == 1) != same {
				t.Fatalf("beside one out to host-1: %v, sent %q", beside, s.asked)
			}
			s.asked = nil
			if err := send(second); err != nil || len(s.asked) != 1 {
				t.Fatalf("once it had returned: %v, sent %q", err, s.asked)
			}
		})
	}
}

// A COMPLETION THAT ARRIVES WHILE ANOTHER LEASE'S DESTROY IS OUT is kept as its own, with its own result.
func TestACompletionArrivesWhileAnothersDestroyIsOut(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	first := s.owedOn(t, "host-1", "Failed", 5)
	second := s.open(t, s.own, "host-2", statesRequest)
	var handled error
	s.during = func() {
		s.during = nil
		handled = s.l.handle(t.Context(), &Message{MessageID: 6, Statistics: &Statistics{},
			Completed: []dispatch.Job{finishedJob(second, "Succeeded")}})
	}
	s.due()
	s.settle(t)
	s.due()
	s.settle(t)

	if handled != nil {
		t.Fatal(handled)
	}
	if left := s.openIDs(t); len(left) != 0 || !s.sentBoth(endOf(first.ID, "host-1", alloc.PhaseDone, "Failed"),
		endOf(second.ID, "host-2", alloc.PhaseDone, "Succeeded")) {
		t.Errorf("sent %q, open %q", s.asked, left)
	}
}

// A RETIREMENT LEAVES ITS DESTROY ONLY TO A COMPLETION THAT WILL SEND ONE for that lease.
func TestOnlyACompletionStillToBeSentIsWaitedFor(t *testing.T) {
	t.Parallel()

	done := dispatch.Job{RequestID: 7, CompletionID: 5, Result: "Succeeded"}
	for name, tc := range map[string]struct {
		id    workID
		entry pendingCleanup
		owes  bool
	}{
		"its own":         {workID("mine"), pendingCleanup{job: done}, true},
		"no result":       {workID("mine"), pendingCleanup{job: dispatch.Job{RequestID: 7}}, false},
		"released":        {workID("mine"), pendingCleanup{job: done, releaseOnly: true}, false},
		"settled":         {workID("mine"), pendingCleanup{job: done, retireOnly: true}, false},
		"another lease's": {workID("other"), pendingCleanup{job: done}, false},
	} {
		l := NewListener(nil, "linux", &fakeSession{})
		l.keepWork(tc.id, &tc.entry)
		if got := l.completionOwes("mine"); got != tc.owes {
			t.Errorf("%s: waited for %t, want %t", name, got, tc.owes)
		}
	}
}

// A FORCED LEASE THAT CANNOT BE READ IS NOT DONE, or its room would be given away with its machine running.
func TestAForcedLeaseUnreadIsNotDone(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	target := targetFor(s.open(t, s.own, "host-1", statesRequest), s.own, statesRequest)
	if err := execAll(s.db, `ALTER TABLE leases RENAME TO leases_away`); err != nil {
		t.Fatal(err)
	}
	if err := s.l.destroyTarget(t.Context(), &target); err == nil || len(s.asked) != 0 {
		t.Errorf("answered %v and sent %q, want an error and nothing sent", err, s.asked)
	}
}

// NOTHING IS SENT WHERE THE LEDGER CANNOT SAY WHO ELSE HAS THE REQUEST, though the lease in hand names its
// node: a command carries only the request, and could end another lease's machine. The same holds of a
// retirement whose node said nothing ran, which is asked by the request alone.
func TestNothingIsSentWhileWhoHasTheRequestIsUnread(t *testing.T) {
	t.Parallel()

	for name, send := range map[string]func(*completionStates, *alloc.Lease) error{
		"a completion's": func(s *completionStates, lease *alloc.Lease) error {
			return s.l.endCompute(t.Context(), finishedJob(lease, "Succeeded"), lease, alloc.PhaseDone,
				dispatch.CacheAuthority{})
		},
		"a retirement's": func(s *completionStates, lease *alloc.Lease) error {
			s.l.provedGone(lease.ID)
			s.l.keepWork(workID(lease.ID), &pendingCleanup{deregistered: true})

			return s.l.destroyRetired(t.Context(), dispatch.Job{RequestID: statesRequest}, lease)
		},
	} {
		s := newCompletionStates(t)
		lease := s.open(t, s.own, "host-1", statesRequest)
		if err := execAll(s.db, `ALTER TABLE leases RENAME TO leases_away`); err != nil {
			t.Fatal(err)
		}

		err := send(s, lease)
		if err == nil || !strings.Contains(err.Error(), "read who else has request") || len(s.asked) != 0 {
			t.Errorf("%s: answered %v and sent %q, want the failed read and nothing sent", name, err, s.asked)
		}

		if err := execAll(s.db, `ALTER TABLE leases_away RENAME TO leases`); err != nil {
			t.Fatal(err)
		}
		if err := send(s, lease); err != nil || len(s.asked) != 1 {
			t.Errorf("%s: with it read, answered %v and sent %q, want one destroy", name, err, s.asked)
		}
	}
}

// A FINISHED RUNNER WHOSE LEASE COULD NOT BE READ IS STILL REGISTERED, so the cleanup loop asks GitHub to
// remove it before its machine is ended.
func TestARunnerWhoseLeaseIsUnreadIsRemovedLater(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	job := finishedJob(lease, "Succeeded")
	job.CompletionID = 5
	if _, err := s.l.recordCompletion(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if err := execAll(s.db, `ALTER TABLE leases RENAME TO leases_away`); err != nil {
		t.Fatal(err)
	}
	if !s.l.parkCompletion(t.Context(), job) {
		t.Fatal("the completion was not parked")
	}
	if len(s.registry.names) != 0 {
		t.Errorf("GitHub was asked to remove %q with the lease unread", s.registry.names)
	}

	if err := execAll(s.db, `ALTER TABLE leases_away RENAME TO leases`); err != nil {
		t.Fatal(err)
	}
	s.settle(t)
	s.want(t, "with it read", []string{endOf(lease.ID, "host-1", alloc.PhaseDone, "Succeeded")}, false)
	if !slices.Equal(s.registry.names, []string{provider.InstanceName(lease.ID)}) {
		t.Errorf("GitHub was asked to remove %q, want this lease's runner, once", s.registry.names)
	}
}

// A FORCED LEASE THAT ENDED AFTER IT WAS LISTED IS DONE, and nothing is sent for it: a newer job can have
// its request by then.
func TestAForcedLeaseThatEndedSendsNothing(t *testing.T) {
	t.Parallel()

	s := newCompletionStates(t)
	lease := s.open(t, s.own, "host-1", statesRequest)
	target := targetFor(lease, s.own, statesRequest)
	s.end(t, lease)
	if err := s.l.destroyTarget(t.Context(), &target); err != nil {
		t.Errorf("answered %v, want it done", err)
	}
	s.want(t, "after it", nil, false)
}

package server

import (
	"errors"
	"log/slog"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
)

// heldRequestStage is a tier whose job J was given a machine by a control plane that then
// stopped before it acknowledged GitHub's message, and the listener of its successor, which
// is handed that message again.
type heldRequestStage struct {
	a        *alloc.Allocator
	tier     string
	request  int64
	first    *alloc.Lease
	launched []int64
	lines    *logLines
	next     *Listener
}

// listen is a listener of the tier that records what it launches.
func (st *heldRequestStage) listen() *Listener {
	return NewListener(st.a, st.tier, &fakeSession{}, WithLogger(slog.New(slog.NewJSONHandler(st.lines, nil))),
		WithRunner(&fakeRunner{onLaunch: func(requestID int64) error {
			st.launched = append(st.launched, requestID)

			return nil
		}}))
}

// stageHeldRequest starts J's machine and delivers J again, beside a job K the message only
// counts, so the tier has room and reason to start one more machine.
func stageHeldRequest(t *testing.T) *heldRequestStage {
	t.Helper()

	tiers := []config.Tier{tier("a-work")}
	st := &heldRequestStage{tier: tiers[0].Label, lines: &logLines{}}
	st.a = newAllocator(t, alloc.Limits{MaxVCPU: 8 * tierVCPU, MaxMemory: 64 * config.GiB}, tiers)

	before := st.listen()
	if err := before.handle(t.Context(), directlyAssigned(1, "J", 1)); err != nil {
		t.Fatalf("handle the assignment: %v", err)
	}

	request, err := st.a.IdentifyDirectJob(t.Context(), "J")
	if err != nil {
		t.Fatalf("identify the job: %v", err)
	}

	if !slices.Equal(st.launched, []int64{request}) {
		t.Fatalf("the first control plane launched %v; want J's machine, %d", st.launched, request)
	}

	st.request, st.first, st.launched = request, before.running[request], nil
	st.next = st.listen()

	err = st.next.handle(t.Context(), directlyAssigned(1, "J", 2))
	if slices.Contains(st.launched, request) {
		t.Fatalf("J was given a second machine while its first lease is open: launched %v (%v)", st.launched, err)
	}

	if err != nil {
		t.Fatalf("handle the assignment again: %v", err)
	}

	return st
}

// reconcile runs the pass a listener makes before every poll.
func (st *heldRequestStage) reconcile(t *testing.T, l *Listener, desired int) {
	t.Helper()

	if err := l.reconcilePool(t.Context(), desired); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

// kept is the jobs the ledger still owes a runner.
func (st *heldRequestStage) kept(t *testing.T) []string {
	t.Helper()

	rows, err := st.a.KeptAssignments(t.Context(), st.next.keptSet())
	if err != nil {
		t.Fatalf("read the kept assignments: %v", err)
	}

	jobs := make([]string, 0, len(rows))
	for i := range rows {
		jobs = append(jobs, rows[i].JobID)
	}

	return jobs
}

// A JOB HANDED OVER AGAIN GETS NO SECOND MACHINE WHILE ITS FIRST LEASE IS OPEN (#2717), and
// the log says which lease it waits for. The other job the message counts still gets its
// runner, under a request of its own.
func TestAJobHandedOverAgainGetsNoSecondMachine(t *testing.T) {
	t.Parallel()

	st := stageHeldRequest(t)

	if len(st.launched) != 1 {
		t.Fatalf("launched %v; want one runner, for the other job", st.launched)
	}

	if got := st.kept(t); !slices.Equal(got, []string{"J"}) {
		t.Errorf("the ledger keeps %v; want J, which no runner has taken", got)
	}

	said := st.lines.with(t, "not starting a machine for an assigned job: an open lease already has its "+
		"request number, and that lease's machine may be running the job; it waits for that lease to be "+
		"over, or for another runner of its tier (billet leases held shows what holds a lease)")
	if len(said) != 1 || stringAttr(said[0], "open_lease") != st.first.ID ||
		stringAttr(said[0], "lease") == "" || stringAttr(said[0], "lease") == st.first.ID ||
		stringAttr(said[0], "open_lease_state") != string(alloc.PhaseAssigned) {
		t.Fatalf("logged %v; want one line naming the refused lease and the open one, %s", said, st.first.ID)
	}

	// THE LEASE BOUGHT FOR J IS STILL HELD HERE, so the other job's runner took it: a lease in no
	// book is charged and never renewed.
	if took := st.next.running[st.launched[0]]; took == nil || took.ID != stringAttr(said[0], "lease") {
		t.Errorf("the other job's runner has lease %+v; want the refused one, %s", took,
			stringAttr(said[0], "lease"))
	}
}

// AND IT STARTS ONCE THAT LEASE IS OVER, in the process that refused it and in one started
// since, which has nothing but the ledger and GitHub's count.
func TestARefusedJobStartsOnceItsFirstLeaseIsOver(t *testing.T) {
	t.Parallel()

	for name, restarted := range map[string]bool{"in the same process": false, "after a restart": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := stageHeldRequest(t)
			l := st.next

			if restarted {
				l = st.listen()
			}

			st.launched = nil
			st.reconcile(t, l, 2)

			if len(st.launched) != 0 {
				t.Fatalf("launched %v while the first lease is open", st.launched)
			}

			if err := st.a.Release(t.Context(), st.first.ID, st.first.Epoch, alloc.PhaseFailed); err != nil {
				t.Fatalf("end the first lease: %v", err)
			}

			st.reconcile(t, l, 2)

			if len(st.launched) != 1 {
				t.Fatalf("launched %v once the first lease was over; want the refused job's one runner",
					st.launched)
			}
		})
	}
}

// WHERE THE FIRST MACHINE RUNS THE JOB AFTER ALL, nothing further is started for it: not
// when it begins, and not once it is over and its lease with it.
func TestARefusedJobItsFirstMachineRunsStartsNoOther(t *testing.T) {
	t.Parallel()

	st := stageHeldRequest(t)
	st.launched = nil

	runner, err := st.a.PoolRunnerByLease(t.Context(), st.first.ID)
	if err != nil {
		t.Fatalf("read the first machine's runner: %v", err)
	}

	job := dispatch.Job{JobID: "J", RunID: 9, RunnerID: 4242, RunnerName: runner.RunnerName}

	if err := st.next.handle(t.Context(), &Message{MessageID: 2,
		Statistics: &Statistics{TotalAssignedJobs: 2}, Started: []dispatch.Job{job}}); err != nil {
		t.Fatalf("handle the start: %v", err)
	}

	if got := st.kept(t); len(got) != 0 {
		t.Errorf("the ledger still keeps %v after the job began", got)
	}

	st.reconcile(t, st.next, 2)

	job.Result = "succeeded"

	if err := st.next.handle(t.Context(), &Message{MessageID: 3,
		Statistics: &Statistics{TotalAssignedJobs: 1}, Completed: []dispatch.Job{job}}); err != nil {
		t.Fatalf("handle the completion: %v", err)
	}

	if _, err := st.a.Lease(t.Context(), st.first.ID); !errors.Is(err, alloc.ErrLeaseNotFound) {
		t.Fatalf("the first lease after its job completed: %v; want it over", err)
	}

	st.reconcile(t, st.next, 1)

	if len(st.launched) != 0 {
		t.Fatalf("launched %v for a job its first machine ran", st.launched)
	}
}

// A PROMISED LEASE THE REFUSAL FREES IS HELD AGAIN, never lost from both books: it is
// charged until something here renews it or lets it go.
func TestARefusedOffersLeaseIsHeldAgain(t *testing.T) {
	t.Parallel()

	st := stageHeldRequest(t)
	l := st.listen()

	leases, err := st.a.Escrow(t.Context(), st.tier, 1)
	if err != nil || len(leases) != 1 {
		t.Fatalf("buy a lease: %v, %v", leases, err)
	}

	l.acquiring[st.request] = &promise{lease: leases[0], actual: actualJobIdentity{job: "J"}}

	lease, start, err := l.assign(t.Context(), dispatch.Job{JobID: "J"})
	if err != nil || start || lease != nil {
		t.Fatalf("assign answered %+v, %v, %v; want nothing to start", lease, start, err)
	}

	if len(l.acquiring) != 0 || len(l.held) != 1 || l.held[0].ID != leases[0].ID {
		t.Errorf("after the refusal %d promises and held leases %+v; want the one lease held",
			len(l.acquiring), l.held)
	}

	if _, running := l.running[st.request]; running {
		t.Error("the refused job is counted as running")
	}
}

// A MESSAGE THAT CARRIES NO COUNT NEVER READS AS A COUNT OF NONE: what was known stands, or
// stays unknown, and the refusal says that only a count starts the job later.
func TestARefusalWithoutACountSaysSoAndKeepsWhatWasKnown(t *testing.T) {
	t.Parallel()

	for name, known := range map[string]bool{"a count known": true, "none known": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := stageHeldRequest(t)
			l := st.next

			if !known {
				l = st.listen()
			}

			st.launched = nil

			if err := l.handle(t.Context(), &Message{MessageID: 2,
				Assigned: []dispatch.Job{{JobID: "J"}}}); err != nil {
				t.Fatalf("handle the assignment without a count: %v", err)
			}

			if len(st.launched) != 0 {
				t.Errorf("launched %v; want nothing", st.launched)
			}

			said := st.lines.with(t, "not starting a machine for an assigned job whose message carried "+
				"no count of assigned jobs")
			if len(said) != 1 || stringAttr(said[0], "open_lease") != st.first.ID ||
				stringAttr(said[0], "lease") == "" || stringAttr(said[0], "lease") == st.first.ID {
				t.Errorf("logged %v; want one line naming both leases, the open one %s", said, st.first.ID)
			}

			switch {
			case known && (l.observed == nil || l.observed.TotalAssignedJobs != 2):
				t.Errorf("the count is %+v; want the last one GitHub gave, 2", l.observed)
			case !known && l.observed != nil:
				t.Errorf("the count is %+v; want none known", l.observed)
			}
		})
	}
}

// TWO ORGANIZATIONS NUMBER THEIR REQUESTS APART, so both can have a request 7. The second's
// job is refused that number and takes a pool runner under one of its own, in the same
// message, and the first's machine is untouched by all of it, the second job's end included.
func TestTwoTargetsWithOneRequestNumberKeepTheirMachines(t *testing.T) {
	t.Parallel()

	const request = 7

	tiers := []config.Tier{tier("a-one"), tier("b-two")}
	a := newAllocator(t, alloc.Limits{MaxVCPU: 8 * tierVCPU, MaxMemory: 64 * config.GiB}, tiers)

	type machines struct{ launched, destroyed []int64 }

	listen := func(tier, target string, m *machines) *Listener {
		return NewListener(a, tier, &fakeSession{}, WithGitHubTarget(target), WithRunner(&fakeRunner{
			onLaunch: func(id int64) error {
				m.launched = append(m.launched, id)

				return nil
			},
			onDestroy: func(id int64) error {
				m.destroyed = append(m.destroyed, id)

				return nil
			},
			onDestroyCompleted: func(id int64, _ string) error {
				m.destroyed = append(m.destroyed, id)

				return nil
			}}))
	}

	var ones, twos machines

	one, two := listen(tiers[0].Label, "org-one", &ones), listen(tiers[1].Label, "org-two", &twos)

	if err := one.handle(t.Context(), &Message{MessageID: 1, Statistics: &Statistics{TotalAssignedJobs: 1},
		Assigned: []dispatch.Job{{JobID: "J-one", RequestID: request, RunID: 1}}}); err != nil {
		t.Fatalf("the first organization's assignment: %v", err)
	}

	first := one.running[request]
	if first == nil || !slices.Equal(ones.launched, []int64{request}) {
		t.Fatalf("the first organization launched %v on %+v; want request %d", ones.launched, first, request)
	}

	before, err := a.Lease(t.Context(), first.ID)
	if err != nil {
		t.Fatalf("read the first organization's lease: %v", err)
	}

	job := dispatch.Job{JobID: "J-two", RequestID: request, RunID: 2}
	if err := two.handle(t.Context(), &Message{MessageID: 1, Statistics: &Statistics{TotalAssignedJobs: 1},
		Assigned: []dispatch.Job{job}}); err != nil {
		t.Fatalf("the second organization's assignment: %v", err)
	}

	if len(twos.launched) != 1 || twos.launched[0] == request {
		t.Fatalf("the second organization launched %v; want one runner, under another number", twos.launched)
	}

	runners, err := a.PoolRunners(t.Context(), tiers[1].Label)
	if err != nil || len(runners) != 1 {
		t.Fatalf("the second organization's runners: %v, %v; want one", runners, err)
	}

	job.RunnerID, job.RunnerName = 4242, runners[0].RunnerName
	if err := two.handle(t.Context(), &Message{MessageID: 2, Statistics: &Statistics{TotalAssignedJobs: 1},
		Started: []dispatch.Job{job}}); err != nil {
		t.Fatalf("the second organization's start: %v", err)
	}

	if bound, err := a.PoolRunnerByLease(t.Context(), runners[0].LeaseID); err != nil ||
		bound.Status != alloc.PoolRunnerBusy || bound.JobID != "J-two" || bound.ActualRequestID != request {
		t.Errorf("the second organization's runner is %+v (%v); want it busy with its job", bound, err)
	}

	job.Result = "succeeded"
	if err := two.handle(t.Context(), &Message{MessageID: 3, Statistics: &Statistics{},
		Completed: []dispatch.Job{job}}); err != nil {
		t.Fatalf("the second organization's completion: %v", err)
	}

	if !slices.Equal(twos.destroyed, twos.launched) {
		t.Errorf("the second organization's end destroyed %v; want its own machine, %v", twos.destroyed,
			twos.launched)
	}

	held, err := a.Lease(t.Context(), first.ID)
	if err != nil || held.Phase != before.Phase || held.Epoch != before.Epoch ||
		held.RequestID != request || one.running[request] == nil || len(ones.destroyed) != 0 {
		t.Errorf("the first organization's machine is %+v (%v), destroyed %v; want it untouched", held, err,
			ones.destroyed)
	}
}

// A CANCELLATION THAT NAMES NO RUNNER ENDS ONLY ITS OWN JOB. GitHub gives a directly assigned
// job the number 0, so its number is the one billet gave its job id; and a completion whose
// job billet never numbered is set aside, never a teardown of request 0 or of another job's.
func TestACancellationWithoutARunnerNeverReachesAnotherMachine(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		job      string
		numbered bool
	}{
		"a job billet declined":    {job: "J-declined", numbered: true},
		"a job billet never saw":   {job: "J-unknown"},
		"a completion with no job": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// ROOM FOR ONE, which the running job has.
			tiers := []config.Tier{tier("a-work")}
			a := newAllocator(t, alloc.Limits{MaxVCPU: tierVCPU, MaxMemory: 64 * config.GiB}, tiers)

			var destroyed []int64

			l := NewListener(a, tiers[0].Label, &fakeSession{}, WithRunner(&fakeRunner{
				onDestroy: func(id int64) error {
					destroyed = append(destroyed, id)

					return nil
				},
				onDestroyCompleted: func(id int64, _ string) error {
					destroyed = append(destroyed, id)

					return nil
				}}))

			if err := l.handle(t.Context(), directlyAssigned(1, "J-running", 1)); err != nil {
				t.Fatalf("handle the running job: %v", err)
			}

			running, err := a.IdentifyDirectJob(t.Context(), "J-running")
			if err != nil || l.running[running] == nil {
				t.Fatalf("the running job is %d (%v) with lease %+v; want it running", running, err,
					l.running[running])
			}

			if err := l.handle(t.Context(), directlyAssigned(2, "J-declined", 2)); err != nil {
				t.Fatalf("handle the declined job: %v", err)
			}

			err = l.handle(t.Context(), &Message{MessageID: 3, Completed: []dispatch.Job{
				{JobID: tc.job, Result: "canceled"}}})

			if tc.numbered {
				if err != nil {
					t.Fatalf("handle the cancellation: %v", err)
				}

				id, exists, err := a.DirectJobIdentity(t.Context(), tc.job)
				if err != nil || !exists || id == running {
					t.Fatalf("the declined job's number is %d, %t, %v; want one of its own", id, exists, err)
				}

				// IT NEVER HAD A MACHINE, so no node is asked and nothing is left to ask later.
				if underNumber(l, id) != nil {
					t.Errorf("the declined job's completion is still held: %+v", underNumber(l, id))
				}
			} else if !errors.Is(err, errQuarantinableCompletion) {
				t.Errorf("handling it answered %v; want it set aside as having no safe identity", err)
			}

			if len(destroyed) != 0 {
				t.Errorf("destroyed %v; want nothing, and never 0 or the running job's %d", destroyed, running)
			}

			if _, err := a.Lease(t.Context(), l.running[running].ID); err != nil {
				t.Errorf("the running job's lease: %v; want it open", err)
			}
		})
	}
}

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

	said := st.lines.with(t, "not starting a second machine for an assigned job: a lease already started "+
		"for it is still open, and its machine may be running the job; the job starts once that lease is "+
		"over (billet leases held shows what holds one)")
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

	job := dispatch.Job{JobID: "J", RunID: 9, RunnerID: runner.RunnerID, RunnerName: runner.RunnerName}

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

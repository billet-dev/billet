package e2e

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/fakeactions"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/state"
)

// A NODE THAT RESTARTS TWICE UNDER ONE JOB, away for longer than a lease lives the second time, gets that
// job back by itself. Its first new process takes the lease over and alone renews it, so nobody does while
// the host is away: the lease is quarantined, still charged, its machine left running. The next process
// takes it over again and renews it, and the job's end frees its room with nobody doing anything.
func TestAJobOutlivesTwoRestartsOfItsNode(t *testing.T) {
	t.Run("its start told", func(t *testing.T) { outlivesTwoRestarts(t, true) })
	// GITHUB'S WORD THAT THE RUNNER IS BUSY is then all that says a job is on it.
	t.Run("its start not heard", func(t *testing.T) { outlivesTwoRestarts(t, false) })
}

func outlivesTwoRestarts(t *testing.T, told bool) {
	t.Helper()

	// LONG ENOUGH that a loaded host's stalled renewal is not a lease run out (#188).
	const ttl = 10 * time.Second

	w := newWiredCodeBuild(t, withWiredLeaseTTL(ttl))

	const requestID = 7003

	w.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", requestID, "push", testTier))
	// ASKED FOR ITS REPOSITORY'S IDS by a pass this test outlasts, which nothing here is about.
	w.plane.setREST(http.NotFound)
	stop := sync.OnceFunc(w.run(t))
	t.Cleanup(stop)
	waitUntil(t, "billet to bid for the available job", func() bool { return len(w.plane.acquiredIDs()) > 0 })
	w.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", requestID, "push", testTier))

	name := w.awaitOneRunning(t)[0]
	leaseID, ours := provider.LeaseOf(name)
	if !ours {
		t.Fatalf("build %q does not carry a billet lease name", name)
	}

	read := func() *alloc.Lease {
		t.Helper()

		lease, err := w.alloc.Lease(t.Context(), leaseID)
		if err != nil {
			t.Fatalf("the running job's lease: %v", err)
		}

		return lease
	}
	start := func() func() {
		t.Helper()

		hurry := make(chan struct{})
		loop := startNodeLoop(t, testLogger(t), w.wireAddr, nodeProcess{host: w.node, deployment: w.deployment,
			provider: w.providers(t), kind: config.ProviderCodeBuild, shapes: w.shapes, hurry: hurry})
		end := sync.OnceFunc(func() {
			close(hurry)
			loop.stop()
		})
		t.Cleanup(end)
		waitUntil(t, "the new process to be the one the plane talks to", func() bool {
			return w.wire.CurrentIncarnationForTest(w.node) == loop.incarnation
		})

		return end
	}

	// GITHUB SAYS THE JOB RUNS on this runner, as it does of every job that runs.
	on := fakeactions.JobFields{RunnerID: 99, RunnerName: name}
	w.plane.setRunnerBusy(true)
	if told {
		w.plane.queue(fakeactions.StatisticsJSON(0, 1),
			on.Apply(fakeactions.JobJSON("JobStarted", requestID, "push", testTier)))
		awaitAck(t, w.stack, 3)
	}
	if member, err := w.alloc.PoolRunnerByLease(t.Context(), leaseID); err != nil ||
		(member.Status == alloc.PoolRunnerBusy) != told {
		t.Fatalf("the job's runner is %+v, %v, want its start on record: %t", member, err, told)
	}

	// THE FIRST RESTART: the new process takes the job over.
	w.stopNode()
	away := start()
	waitUntil(t, "the first new process to take the job over", func() bool {
		return read().Phase == alloc.PhaseCustody
	})
	before := read().Epoch
	renewed(t, w.db, leaseID)

	// THE SECOND, and the host stays away past the lease's life.
	away()
	waitUntil(t, "the lease nobody renews to be quarantined", func() bool {
		return read().Phase == alloc.PhaseQuarantine
	})
	if got := read().Epoch; got == before {
		t.Fatalf("the quarantined lease kept epoch %d, so its holder was never fenced", got)
	}

	start()

	// ITS NEW PROCESS TAKES IT OVER AND RENEWS IT, past more than one life of the lease.
	renewed(t, w.db, leaseID)
	since, err := time.Parse(time.RFC3339Nano, readExpiry(t, w.db, leaseID))
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the new process to renew the job's lease past the life it first gave it", func() bool {
		until, err := time.Parse(time.RFC3339Nano, readExpiry(t, w.db, leaseID))

		return err == nil && until.After(since.Add(ttl))
	})

	if stopped := w.fake.stoppedIDs(); len(stopped) != 0 {
		t.Fatalf("the running job's build was stopped: %v", stopped)
	}
	if usage, err := w.alloc.Usage(t.Context()); err != nil || usage.Leases != 1 || usage.VCPU != 4 {
		t.Fatalf("charged %+v, %v, want the one job's room and no second machine", usage, err)
	}

	// THE JOB ENDS, and its room comes back by itself.
	on.Result = "Succeeded"
	done := on.Apply(fakeactions.JobJSON("JobCompleted", requestID, "push", testTier))
	w.finishBuild(t, name)
	w.plane.setRunnerBusy(false)
	w.plane.queue(fakeactions.StatisticsJSON(0, 0), done)
	waitUntil(t, "the job's room to be free", func() bool {
		_, err := w.alloc.Lease(t.Context(), leaseID)

		return errors.Is(err, alloc.ErrLeaseNotFound)
	})
	if usage, err := w.alloc.Usage(t.Context()); err != nil || usage.Leases != 0 {
		t.Fatalf("after the job %+v is charged, %v, want nothing", usage, err)
	}
	waitUntil(t, "GitHub's result on the job's record", func() bool {
		var result string
		err := w.db.View(t.Context(), func(q state.Querier) error {
			return q.QueryRowContext(t.Context(), `SELECT result FROM job_history WHERE lease_id = $1`, leaseID).
				Scan(&result)
		})

		return err == nil && strings.EqualFold(result, "succeeded")
	})

	// A START NEVER HEARD LEAVES BILLET'S OWN VERDICT OPEN: a runner GitHub calls idle before the completion
	// arrives is, as far as anything here knows, one that never ran a job.
	if !told {
		return
	}
	if outcome, err := w.alloc.HistoryOutcome(t.Context(), leaseID); err != nil || outcome != string(alloc.PhaseDone) {
		t.Fatalf("the finished job is recorded %q, %v", outcome, err)
	}
}

// renewed waits for a lease's expiry to move twice.
func renewed(t *testing.T, db *state.DB, leaseID string) {
	t.Helper()

	for range 2 {
		was := readExpiry(t, db, leaseID)
		waitUntil(t, "the job's lease to be renewed", func() bool { return readExpiry(t, db, leaseID) > was })
	}
}

// readExpiry is when the ledger says a lease runs out unless it is renewed.
func readExpiry(t *testing.T, db *state.DB, leaseID string) string {
	t.Helper()

	var at string
	if err := db.View(t.Context(), func(q state.Querier) error {
		return q.QueryRowContext(t.Context(), `SELECT expires_at FROM leases WHERE id = $1`, leaseID).Scan(&at)
	}); err != nil {
		t.Fatal(err)
	}

	return at
}

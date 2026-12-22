package e2e

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/fakeactions"
	"github.com/billet-dev/billet/internal/provider"
)

// A FINISHED JOB IS ENDED BY ITS NODE'S NEXT PROCESS, THOUGH THE LAST ONE LEFT NO TEARDOWN BEHIND.
//
// The reference deployment's rollout of 2026-12-22: a completion reached a node process being replaced,
// which answered that it held the lease and ended before its teardown reached the ledger. The next
// process adopted the lease as a running job, the control plane had given the completion up, and the
// finished job's VM held its capacity until a person ended it. A node of an older release still leaves
// that behind, so what it leaves is staged in the ledger and at the backend, and the control plane alone
// has to end it.
func TestAFinishedJobWhoseTeardownWasLostIsEndedByTheNextProcess(t *testing.T) {
	w := newWiredCodeBuild(t)

	const requestID = 7003

	w.plane.queue(fakeactions.StatisticsJSON(1, 0),
		fakeactions.JobJSON("JobAvailable", requestID, "push", testTier))

	stop := sync.OnceFunc(w.run(t))
	t.Cleanup(stop)

	waitUntil(t, "billet to bid for the available job", func() bool {
		return len(w.plane.acquiredIDs()) > 0
	})

	w.plane.queue(fakeactions.StatisticsJSON(0, 1),
		fakeactions.JobJSON("JobAssigned", requestID, "push", testTier))

	names := w.awaitOneRunning(t)
	leaseID, ours := provider.LeaseOf(names[0])
	if !ours {
		t.Fatalf("build %q does not carry a billet lease name", names[0])
	}
	build, ok := w.fake.idOf(names[0])
	if !ok {
		t.Fatalf("no build carries %q", names[0])
	}

	w.fake.neverConfirmStops()

	done := fakeactions.JobJSON("JobCompleted", requestID, "push", testTier)
	done["result"] = "Succeeded"
	w.plane.queue(fakeactions.StatisticsJSON(0, 0), done)
	awaitAck(t, w.stack, 3)

	waitUntil(t, "the node to hold the finished job's lease", func() bool {
		phase, held := heldPhase(t, w.alloc, leaseID)

		return held && phase == alloc.PhaseTeardown
	})

	w.stopNode()

	// WHAT THE OLDER PROCESS LEFT: the build running, no stop asked of it, and the lease in custody.
	w.fake.neverStopped(build)
	if err := w.db.Tx(t.Context(), func(tx *sql.Tx) error {
		// FROM TEARDOWN ALONE: one the reaper reached first is a quarantine, which no older process leaves.
		res, err := tx.ExecContext(t.Context(), `UPDATE leases SET phase = $1 WHERE id = $2 AND phase = $3`,
			string(alloc.PhaseCustody), leaseID, string(alloc.PhaseTeardown))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("moved %d leases (%w)", n, err)
		}

		return nil
	}); err != nil {
		t.Fatalf("take the teardown back out of the ledger: %v", err)
	}

	w.restartNode(t)

	waitUntil(t, "the finished job's lease to end", func() bool {
		_, err := w.alloc.Lease(t.Context(), leaseID)

		return errors.Is(err, alloc.ErrLeaseNotFound)
	})

	if !slices.Contains(w.fake.stoppedIDs(), build) {
		t.Error("the lease ended and the build was never asked to stop")
	}
	if outcome, err := w.alloc.HistoryOutcome(t.Context(), leaseID); err != nil || outcome != string(alloc.PhaseDone) {
		t.Errorf("the job was recorded %q (%v), want done", outcome, err)
	}
}

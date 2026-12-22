package alloc

import (
	"database/sql"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// EVERY OPEN LEASE WHOSE RESULT IS RECORDED IS LISTED, oldest result first, with its phase, its node and
// whether its completion is still owed; one with no result, one that ended and one a hold keeps are not, and
// a hold past its time hides nothing.
func TestFinishedStillHeldListsWhatAFinishedJobStillHolds(t *testing.T) {
	now := time.Date(2026, 12, 22, 7, 0, 0, 0, time.UTC)
	tiers := []config.Tier{tier("linux", 1, config.GiB)}
	a := newAllocator(t, Limits{MaxVCPU: 16, MaxMemory: 16 * config.GiB}, tiers,
		WithClock(func() time.Time { return now }))

	exec := func(stmt string, args ...any) {
		t.Helper()

		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), stmt, args...)

			return err
		}); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	hold := func(request int64, phase Phase, result string) *Lease {
		t.Helper()

		now = now.Add(time.Minute)
		lease := reserve(t, a, tiers[0].Label)
		if err := a.Assign(t.Context(), lease.ID, lease.Epoch, request, request); err != nil {
			t.Fatalf("Assign: %v", err)
		}
		if err := a.Bind(t.Context(), lease.ID, lease.Epoch, lease.TargetNode); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		if result != "" {
			if err := a.RecordJobResult(t.Context(), lease.ID, result, request); err != nil {
				t.Fatalf("RecordJobResult: %v", err)
			}
		}
		exec(`UPDATE leases SET phase = $1 WHERE id = $2`, string(phase), lease.ID)

		return lease
	}
	holding := func(lease *Lease, until time.Time) {
		t.Helper()

		if _, err := a.OpenLeaseHold(t.Context(), lease.ID, tiers[0].Label, until); err != nil {
			t.Fatalf("OpenLeaseHold: %v", err)
		}
	}

	custody := hold(1, PhaseCustody, "succeeded")
	hold(2, PhaseCustody, "")
	busy := hold(3, PhaseBusy, "failed")
	exec(`INSERT INTO pending_completions (tier, request_id, run_id, result, lease_id, lease_epoch, outcome)
		VALUES ($1, 3, 3, 'failed', $2, 1, 'done')`, tiers[0].Label, busy.ID)
	ended := hold(4, PhaseTeardown, "succeeded")
	if err := a.Release(t.Context(), ended.ID, ended.Epoch, PhaseDone); err != nil {
		t.Fatalf("Release: %v", err)
	}
	holding(hold(5, PhaseCustody, "failed"), now.Add(time.Hour))
	overdue := hold(6, PhaseTeardown, "failed")
	overdueAt := now.Add(time.Second)
	holding(overdue, overdueAt)
	now = now.Add(time.Minute)

	got, err := a.FinishedStillHeld(t.Context())
	if err != nil {
		t.Fatalf("FinishedStillHeld: %v", err)
	}

	if got[len(got)-1].KeptUntil != ts(overdueAt) {
		t.Errorf("the ended hold is said to end at %q, want %q", got[len(got)-1].KeptUntil, ts(overdueAt))
	}
	got[len(got)-1].KeptUntil = ""

	want := []FinishedLease{
		{ID: custody.ID, Phase: PhaseCustody, Result: "succeeded"},
		{ID: busy.ID, Phase: PhaseBusy, Result: "failed", Owed: true},
		{ID: overdue.ID, Phase: PhaseTeardown, Result: "failed"},
	}
	if len(got) != len(want) {
		t.Fatalf("still held = %+v, want %d", got, len(want))
	}
	for i := range want {
		want[i].Tier, want[i].Node = tiers[0].Label, custody.TargetNode
		if got[i].ResultAt == "" {
			t.Errorf("lease %s says no time for its result", got[i].ID)
		}
		got[i].ResultAt = ""
		if got[i] != want[i] {
			t.Errorf("still held %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

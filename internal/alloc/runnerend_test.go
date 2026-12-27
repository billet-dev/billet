package alloc

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// THE FIRST PROOF STANDS, it is one lease's alone, and anything that is no proof is refused.
func TestARunnersEndIsWrittenOnce(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{tier("linux", 1, config.GiB)}
	a := newAllocator(t, Limits{MaxVCPU: 16, MaxMemory: 16 * config.GiB}, tiers)
	lease, other := reserve(t, a, tiers[0].Label), reserve(t, a, tiers[0].Label)

	read := func(id string) RunnerEnd {
		t.Helper()

		end, err := a.RunnerEndOf(t.Context(), id)
		if err != nil {
			t.Fatalf("RunnerEndOf(%s): %v", id, err)
		}

		return end
	}

	if end := read(lease.ID); end.Proved() || end != (RunnerEnd{}) {
		t.Fatalf("a new lease's runner reads %+v, want no proof", end)
	}

	for _, bad := range []struct {
		lease, cause string
		id           int64
	}{{"", RunnerRemoved, 1}, {lease.ID, "", 1}, {lease.ID, "retired", 1}, {lease.ID, RunnerRemoved, -1}, {lease.ID, RunnerCompleted, -1},
		{lease.ID, RunnerRemoved, 0}} {
		if err := a.RecordRunnerEnd(t.Context(), bad.lease, bad.cause, bad.id); err == nil {
			t.Errorf("RecordRunnerEnd(%q, %q, %d) was accepted", bad.lease, bad.cause, bad.id)
		}
	}

	if err := a.RecordRunnerEnd(t.Context(), lease.ID, RunnerCompleted, 77); err != nil {
		t.Fatalf("RecordRunnerEnd: %v", err)
	}

	first := read(lease.ID)
	if !first.Proved() || first.Cause != RunnerCompleted || first.RunnerID != 77 || first.At.IsZero() {
		t.Fatalf("recorded %+v, want a completion of runner 77, dated", first)
	}

	if err := a.RecordRunnerEnd(t.Context(), lease.ID, RunnerRemoved, 78); err != nil {
		t.Fatalf("RecordRunnerEnd again: %v", err)
	}

	if again := read(lease.ID); again != first {
		t.Errorf("a second proof wrote over the first: %+v, want %+v", again, first)
	}

	if end := read(other.ID); end.Proved() {
		t.Errorf("another lease's runner reads %+v", end)
	}

	if (RunnerEnd{Cause: RunnerRemoved}).Proved() || !(RunnerEnd{Cause: RunnerCompleted}).Proved() {
		t.Error("a removal that names no runner is a proof, or a completion that names none is not")
	}

	if (RunnerEnd{Cause: "retired", RunnerID: 1}).Proved() {
		t.Error("a cause this billet does not know is a proof")
	}

	if err := a.RecordRunnerEnd(t.Context(), "no-such-lease", RunnerRemoved, 1); err != nil {
		t.Errorf("recording on a lease that is gone = %v, want nil", err)
	}

	var rows int
	if err := a.db.View(t.Context(), func(q querier) error {
		return q.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM lease_runner_ends`).Scan(&rows)
	}); err != nil || rows != 1 {
		t.Errorf("%d leases have a proof (%v), want the one that is there", rows, err)
	}

	if _, err := a.RunnerEndOf(t.Context(), "no-such-lease"); !errors.Is(err, ErrLeaseNotFound) {
		t.Errorf("reading a lease that is gone = %v, want ErrLeaseNotFound", err)
	}
}

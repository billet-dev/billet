package alloc

import (
	"database/sql"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// THE EARLIEST START IS THE EARLIEST ANY JOB'S HISTORY RECORDS, a job that never started
// counting for none, and a ledger that records no start says it records none.
func TestEarliestJobStartIsTheEarliestRecordedStart(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("linux", 2, 8*config.GiB)})

	if _, ok, err := a.EarliestJobStart(t.Context()); err != nil || ok {
		t.Fatalf("an empty ledger: recorded %t, %v; want none", ok, err)
	}

	base := time.Date(2026, 10, 16, 7, 0, 0, 0, time.UTC)
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		for lease, started := range map[string]string{
			"later":         ts(base.Add(time.Hour)),
			"earliest":      ts(base),
			"never-started": "",
		} {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_history
				(lease_id, tier, repo, workflow_ref, job_name, run_id, github_run_id, run_attempt, result,
				 result_at, disruption, queued_at, started_at, github_queued_at, vcpu, memory,
				 price_micros_per_hour)
				VALUES ($1, 'small', 'acme/api', 'acme/api/.github/workflows/ci.yml@refs/heads/main', 'test', 5, 6,
				        1, 'failed', 't', 'spot', 't', $2, 't', 2, 8, 9)`, lease, started); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("write the rows: %v", err)
	}

	earliest, ok, err := a.EarliestJobStart(t.Context())
	if err != nil || !ok || !earliest.Equal(base) {
		t.Errorf("earliest = %s (recorded %t, %v); want %s", earliest, ok, err, base)
	}

	// A STAMP THAT DOES NOT READ is could-not-tell, never a ledger that records nothing.
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO job_history
			(lease_id, tier, repo, workflow_ref, job_name, run_id, github_run_id, run_attempt, result,
			 result_at, disruption, queued_at, started_at, github_queued_at, vcpu, memory,
			 price_micros_per_hour)
			VALUES ('unreadable', 'small', 'acme/api', 'acme/api/.github/workflows/ci.yml@refs/heads/main', 'test',
			        5, 6, 1, 'failed', 't', 'spot', 't', '0000-not-a-time', 't', 2, 8, 9)`)

		return err
	}); err != nil {
		t.Fatalf("write the row: %v", err)
	}
	if earliest, ok, err := a.EarliestJobStart(t.Context()); err == nil || ok {
		t.Errorf("an unreadable earliest stamp answered %s, recorded %t, %v; want an error", earliest, ok, err)
	}
}

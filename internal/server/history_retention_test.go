package server

import (
	"bytes"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// historyLedger is a ledger of finished jobs whose clock the test moves.
func historyLedger(t *testing.T, jobs int) (*alloc.Allocator, *state.DB, []string, *time.Time) {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB},
		[]config.Tier{tier("billet-4vcpu-a")}, alloc.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}
	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{Name: "n", Provider: config.ProviderFirecracker,
		VCPU: 16, Memory: 64 * config.GiB}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}
	ids := make([]string, 0, jobs)
	for range jobs {
		lease, err := a.Reserve(t.Context(), "billet-4vcpu-a")
		if err != nil {
			t.Fatalf("Reserve: %v", err)
		}
		if err := a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseDone); err != nil {
			t.Fatalf("Release: %v", err)
		}
		ids = append(ids, lease.ID)
	}

	return a, db, ids, &now
}

func kept(t *testing.T, a *alloc.Allocator, ids []string) int {
	t.Helper()

	n := 0
	for _, id := range ids {
		switch _, err := a.Job(t.Context(), id); {
		case err == nil:
			n++
		case !errors.Is(err, alloc.ErrLeaseNotFound):
			t.Fatalf("Job: %v", err)
		}
	}

	return n
}

// A PASS DELETES JOBS PAST THE CONFIGURED RETENTION, past one batch, says first what it is
// about to delete, and without the setting deletes none however old.
func TestAPassDeletesJobsPastTheConfiguredHistoryRetention(t *testing.T) {
	t.Parallel()

	a, db, ids, now := historyLedger(t, historyBatchJobs+3)
	off, exported := false, true
	build := func(cfg config.ServerConfig) (*Server, *bytes.Buffer) {
		opts, err := OptionsFromConfig(&config.Config{Server: &cfg})
		if err != nil {
			t.Fatalf("OptionsFromConfig: %v", err)
		}
		var log bytes.Buffer

		return New(a, &fakeProvisioner{}, nil, "test", slog.New(slog.NewTextHandler(&log, nil)), opts...), &log
	}

	*now = now.Add(5 * 365 * 24 * time.Hour)
	unset, _ := build(config.ServerConfig{})
	unset.retirePass(t.Context(), *now)
	if n := kept(t, a, ids); n != len(ids) {
		t.Fatalf("with no retention set, %d of %d jobs are left", n, len(ids))
	}

	// EXPORTED AND NEVER CONFIRMED: nothing goes, said once and not at every pass.
	held, log := build(config.ServerConfig{JobHistoryRetention: "2160h", JobHistoryExported: &exported})
	held.retirePass(t.Context(), *now)
	held.retirePass(t.Context(), *now)
	if n := kept(t, a, ids); n != len(ids) {
		t.Fatalf("with no export confirmed, %d of %d jobs are left", n, len(ids))
	}
	if n := strings.Count(log.String(), "billet usage confirm"); n != 1 {
		t.Errorf("the hold was logged %d times, want once:\n%s", n, log)
	}

	// A RUN'S RECORD GOES IN THE SAME PASS, by its own age.
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO run_pull_request_reads (repository_id, run_id, read_at)
			VALUES (5, 1, '2026-06-01T00:00:00Z')`)

		return err
	}); err != nil {
		t.Fatalf("seed a run's record: %v", err)
	}
	set, log := build(config.ServerConfig{JobHistoryRetention: "2160h", JobHistoryExported: &off})
	set.retirePass(t.Context(), *now)
	if n := kept(t, a, ids); n != 0 {
		t.Errorf("a pass left %d of %d jobs", n, len(ids))
	}
	runs := -1
	if err := db.View(t.Context(), func(q state.Querier) error {
		return q.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM run_pull_request_reads`).Scan(&runs)
	}); err != nil || runs != 0 {
		t.Errorf("a pass left %d old runs' records (%v)", runs, err)
	}
	said := log.String()
	first, last := strings.Index(said, "deleting jobs past"), strings.Index(said, "deleted jobs past")
	if first < 0 || last < first || strings.Count(said, "jobs=53 finished_from=2026-06-01") != 1 ||
		!strings.Contains(said, "jobs=53 scheduler_ids=0 finished_from=2026-06-01") {
		t.Errorf("the pass did not say what it would delete, and then what it did:\n%s", said)
	}
}

// A PASS THAT CANNOT SAY WHAT IT IS ABOUT TO DELETE DELETES NOTHING, and says it, and
// deletes, once it can. The unreadable time is in the first batch; the second would go.
func TestAnUnreadPreviewDeletesNothing(t *testing.T) {
	t.Parallel()

	a, db, ids, now := historyLedger(t, historyBatchJobs+3)
	set := func(at string) {
		if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE job_history SET queued_at = '0', finished_at = $1
				WHERE lease_id = $2`, at, ids[0])

			return err
		}); err != nil {
			t.Fatalf("set the first job's finish: %v", err)
		}
	}
	good := now.Format(time.RFC3339Nano)
	*now = now.Add(100 * 24 * time.Hour)
	var log bytes.Buffer
	s := New(a, &fakeProvisioner{}, nil, "test", slog.New(slog.NewTextHandler(&log, nil)),
		WithJobHistoryRetention(config.JobHistoryPolicy{Retention: 90 * 24 * time.Hour}))

	set("0")
	s.retirePass(t.Context(), *now)
	if n := kept(t, a, ids); n != len(ids) {
		t.Fatalf("a pass whose preview could not be read left %d of %d jobs", n, len(ids))
	}
	set(good)
	s.retirePass(t.Context(), *now)
	if n := kept(t, a, ids); n != 0 || !strings.Contains(log.String(), "deleting jobs past") {
		t.Errorf("the next pass left %d jobs, and logged:\n%s", n, &log)
	}
}

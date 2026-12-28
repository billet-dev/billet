package server

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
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
	for i := range jobs {
		if i > 0 {
			now = now.Add(time.Minute)
		}
		ids = append(ids, finishJob(t, a))
	}

	return a, db, ids, &now
}

// finishJob runs a job to its end now, and returns its lease.
func finishJob(t *testing.T, a *alloc.Allocator) string {
	t.Helper()

	lease, err := a.Reserve(t.Context(), "billet-4vcpu-a")
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if err := a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseDone); err != nil {
		t.Fatalf("Release: %v", err)
	}

	return lease.ID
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

// runReads is how many runs' reads the ledger keeps.
func runReads(t *testing.T, db *state.DB) int {
	t.Helper()

	n := -1
	if err := db.View(t.Context(), func(q state.Querier) error {
		return q.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM run_pull_request_reads`).Scan(&n)
	}); err != nil {
		t.Fatalf("count runs' reads: %v", err)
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

	// RUNS' RECORDS GO IN THE SAME PASS, by their own age and past one batch; and a job
	// of each batch has an id of billet's own.
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		for run := range runBatchRecords + 1 {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO run_pull_request_reads (repository_id, run_id, read_at)
				VALUES (5, $1, '2026-06-01T00:00:00Z')`, run+1); err != nil {
				return err
			}
		}
		for i, lease := range []string{ids[0], ids[len(ids)-1], "newest"} {
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO job_identities (job_id, internal_id) VALUES ($1, $2)`,
				lease, -1-i); err != nil {
				return err
			}
			if _, err := tx.ExecContext(t.Context(), `UPDATE job_history SET request_id = $1 WHERE lease_id = $2`,
				-1-i, lease); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("seed runs' records and ids: %v", err)
	}
	set, log := build(config.ServerConfig{JobHistoryRetention: "2160h", JobHistoryExported: &off})
	// THE WRITER IS LEFT ALONE between two batches of jobs, before the runs' records, and
	// between two batches of those.
	var left [][2]int
	set.betweenHistoryBatches = func(context.Context) bool {
		left = append(left, [2]int{kept(t, a, ids), runReads(t, db)})
		// LEFT ALONE is that another's commit goes through, not only that nothing is deleted.
		ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		defer stop()
		if err := db.Tx(ctx, func(*sql.Tx) error { return nil }); err != nil {
			t.Errorf("a commit in pause %d: %v", len(left), err)
		}

		return true
	}
	set.retirePass(t.Context(), *now)
	if want := [][2]int{{3, runBatchRecords + 1}, {0, runBatchRecords + 1}, {0, 1}}; !slices.Equal(left, want) {
		t.Errorf("the pass paused with %v jobs and runs' records left, want %v", left, want)
	}
	if n := kept(t, a, ids); n != 0 {
		t.Errorf("a pass left %d of %d jobs", n, len(ids))
	}
	if runs := runReads(t, db); runs != 0 {
		t.Errorf("a pass left %d old runs' records", runs)
	}
	said := log.String()
	first, last := strings.Index(said, "deleting jobs past"), strings.Index(said, "deleted jobs past")
	const span = "finished_from=2026-06-01T00:00:00.000Z finished_to=2026-06-01T00:12:00.000Z"
	if first < 0 || last < first || strings.Count(said, "jobs=13 "+span) != 1 ||
		!strings.Contains(said, "jobs=13 scheduler_ids=2 "+span) {
		t.Errorf("the pass did not say what it would delete, and then what it did:\n%s", said)
	}
}

// A PASS THAT CANNOT SAY WHAT IT IS ABOUT TO DELETE DELETES NOTHING, and says it, and
// deletes, once it can. The unreadable time is in the second batch, so the first would go.
func TestAnUnreadPreviewDeletesNothing(t *testing.T) {
	t.Parallel()

	a, db, ids, now := historyLedger(t, historyBatchJobs+3)
	set := func(at string) {
		if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE job_history SET finished_at = $1 WHERE lease_id = $2`, at,
				ids[len(ids)-1])

			return err
		}); err != nil {
			t.Fatalf("set the last job's finish: %v", err)
		}
	}
	good := now.Format(time.RFC3339Nano)
	*now = now.Add(100 * 24 * time.Hour)
	var log bytes.Buffer
	s := New(a, &fakeProvisioner{}, nil, "test", slog.New(slog.NewTextHandler(&log, nil)),
		WithJobHistoryRetention(config.JobHistoryPolicy{Retention: 90 * 24 * time.Hour}))

	set("0")
	s.retirePass(t.Context(), *now)
	if n := kept(t, a, ids); n != len(ids) || !strings.Contains(log.String(), "could not count the jobs") {
		t.Fatalf("a pass whose preview could not be read left %d of %d jobs, and logged:\n%s", n, len(ids), &log)
	}
	set(good)
	s.retirePass(t.Context(), *now)
	if n := kept(t, a, ids); n != 0 || !strings.Contains(log.String(), "deleting jobs past") {
		t.Errorf("the next pass left %d jobs, and logged:\n%s", n, &log)
	}
}

// A PASS WITH NOTHING TO DELETE KEEPS THE ANNOUNCEMENT FOR THE FIRST THAT HAS SOMETHING,
// and what holds CodeBuild jobs back is said once.
func TestTheFirstDeleteIsAnnouncedWheneverItComes(t *testing.T) {
	t.Parallel()

	a, db, ids, now := historyLedger(t, 1)
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO credential_sweeps
			(region, path, swept_at, removed, removed_total, kept, unaccounted, foreign_names, error)
			VALUES ('r', '/a', '2026-06-01T00:00:00Z', 0, 0, 0, 0, 0, 'stopped')`)

		return err
	}); err != nil {
		t.Fatalf("seed a sweep: %v", err)
	}
	var log bytes.Buffer
	s := New(a, &fakeProvisioner{}, nil, "test", slog.New(slog.NewTextHandler(&log, nil)),
		WithJobHistoryRetention(config.JobHistoryPolicy{Retention: 90 * 24 * time.Hour}))

	s.retirePass(t.Context(), *now)
	if strings.Contains(log.String(), "deleting jobs past") {
		t.Fatalf("a pass with nothing to delete announced a delete:\n%s", &log)
	}
	*now = now.Add(100 * 24 * time.Hour)
	s.retirePass(t.Context(), *now)
	if n := kept(t, a, ids); n != 0 || !strings.Contains(log.String(), "deleting jobs past") {
		t.Errorf("%d jobs are left, and the first delete was not announced:\n%s", n, &log)
	}
	ids = append(ids, finishJob(t, a))
	*now = now.Add(100 * 24 * time.Hour)
	s.retirePass(t.Context(), *now)
	if n := kept(t, a, ids); n != 0 || strings.Count(log.String(), "deleting jobs past") != 1 {
		t.Errorf("%d jobs are left, or a later delete was announced again:\n%s", n, &log)
	}
	if n := strings.Count(log.String(), "/a in r stopped on an error"); n != 1 {
		t.Errorf("what holds CodeBuild jobs was logged %d times, want once:\n%s", n, &log)
	}
}

// A PASS WHOSE CONTEXT ENDS IN A PAUSE DELETES NO MORE, jobs or runs' records, and says
// what it deleted.
func TestAHistoryPassStopsAtItsPause(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name             string
		stopAt           int
		jobs, runs, went int
	}{
		{name: "between jobs", stopAt: 1, jobs: 3, runs: 1, went: 10},
		{name: "before the runs' records", stopAt: 2, jobs: 0, runs: 1, went: 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a, db, ids, now := historyLedger(t, historyBatchJobs+3)
			if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), `INSERT INTO run_pull_request_reads (repository_id, run_id, read_at)
					VALUES (5, 1, '2026-06-01T00:00:00Z')`)

				return err
			}); err != nil {
				t.Fatalf("seed a run's record: %v", err)
			}
			*now = now.Add(100 * 24 * time.Hour)
			var log bytes.Buffer
			s := New(a, &fakeProvisioner{}, nil, "test", slog.New(slog.NewTextHandler(&log, nil)),
				WithJobHistoryRetention(config.JobHistoryPolicy{Retention: 90 * 24 * time.Hour}))
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			pauses := 0
			s.betweenHistoryBatches = func(ctx context.Context) bool {
				pauses++
				if pauses == tc.stopAt {
					stop()
				}

				return ctx.Err() == nil
			}

			s.retirePass(ctx, *now)
			if n, runs := kept(t, a, ids), runReads(t, db); n != tc.jobs || runs != tc.runs {
				t.Errorf("%d jobs and %d runs' records are left, want %d and %d", n, runs, tc.jobs, tc.runs)
			}
			if want := fmt.Sprintf("retention\" jobs=%d ", tc.went); !strings.Contains(log.String(), "deleted jobs past their history's "+want) {
				t.Errorf("the log does not say %q:\n%s", want, &log)
			}
			if strings.Contains(log.String(), "level=WARN") {
				t.Errorf("a stopped pass warned:\n%s", &log)
			}

			// THE NEXT PROCESS FINISHES IT, with a job left to delete or none.
			next := New(a, &fakeProvisioner{}, nil, "test", slog.New(slog.DiscardHandler),
				WithJobHistoryRetention(config.JobHistoryPolicy{Retention: 90 * 24 * time.Hour}))
			next.retirePass(t.Context(), *now)
			if n, runs := kept(t, a, ids), runReads(t, db); n != 0 || runs != 0 {
				t.Errorf("the next process left %d jobs and %d runs' records", n, runs)
			}
		})
	}
}

// RUNS' RECORDS ARE ASKED ABOUT UNTIL A PASS HAS READ THEM ALL, then not again until a job
// is deleted: a ledger with nothing to delete is written to once a process, not every pass.
func TestRunsRecordsAreAskedAboutUntilReadAndAfterADelete(t *testing.T) {
	t.Parallel()

	a, db, ids, now := historyLedger(t, 1)
	s := New(a, &fakeProvisioner{}, nil, "test", slog.New(slog.DiscardHandler),
		WithJobHistoryRetention(config.JobHistoryPolicy{Retention: 90 * 24 * time.Hour}))
	asked := 0
	s.betweenHistoryBatches = func(context.Context) bool {
		asked++

		return true
	}
	s.retirePass(t.Context(), *now)
	s.retirePass(t.Context(), *now)
	if asked != 1 {
		t.Errorf("two passes with nothing to delete asked %d times, want once", asked)
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO run_pull_request_reads (repository_id, run_id, read_at)
			VALUES (5, 1, '2026-06-01T00:00:00Z')`)

		return err
	}); err != nil {
		t.Fatalf("seed a run's record: %v", err)
	}
	*now = now.Add(100 * 24 * time.Hour)
	s.retirePass(t.Context(), *now)
	if n, runs := kept(t, a, ids), runReads(t, db); n != 0 || runs != 0 {
		t.Errorf("the pass that deleted a job left %d jobs and %d runs' records", n, runs)
	}
}

// THE PAUSE A SERVER IS BUILT WITH LASTS historyPause, and ends with its context.
func TestTheHistorysPauseLastsAndEndsWithItsContext(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		s := New(nil, &fakeProvisioner{}, nil, "test", slog.New(slog.DiscardHandler))
		began := time.Now()
		if !s.betweenHistoryBatches(t.Context()) || time.Since(began) != 50*time.Millisecond {
			t.Errorf("the pause took %s, want 50ms and to go on", time.Since(began))
		}
		ctx, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer stop()
		began = time.Now()
		if s.betweenHistoryBatches(ctx) || time.Since(began) != 20*time.Millisecond {
			t.Errorf("a pass stopped 20ms into its pause waited %s, want 20ms and to stop", time.Since(began))
		}
	})
}

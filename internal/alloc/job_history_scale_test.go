package alloc

import (
	"database/sql"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// BILLET_TRIM_SCALE_JOBS=250000 measures a trim over a ledger of that many jobs, a year of
// them at one rate: how long each batch holds the writer slot, and what the list and the
// preview cost. It asserts only that what a trim deletes is what its preview counted.
func TestMeasureATrimAtScale(t *testing.T) {
	jobs, err := strconv.Atoi(os.Getenv("BILLET_TRIM_SCALE_JOBS"))
	if err != nil {
		t.Skip("set BILLET_TRIM_SCALE_JOBS to measure")
	}
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	a := retentionFleet(t, &now)
	template := oldJob(t, a, 0)
	first := now.Add(-365 * 24 * time.Hour)
	step := 365 * 24 * time.Hour / time.Duration(jobs)

	columns := func(tx *sql.Tx, table, id string) (string, string) {
		rows, err := tx.QueryContext(t.Context(), `SELECT name FROM pragma_table_info('`+table+`')`)
		if err != nil {
			t.Fatalf("columns: %v", err)
		}
		defer rows.Close()
		into, from := id, "s.id"
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				t.Fatalf("columns: %v", err)
			}
			if c == id {
				continue
			}
			into += ", " + c
			switch c {
			case "request_id":
				from += ", -s.n"
			case "usage_seq":
				from += ", s.n + 1"
			case "queued_at", "finished_at":
				from += ", s.at"
			default:
				from += ", x." + c
			}
		}

		if err := rows.Err(); err != nil {
			t.Fatalf("columns: %v", err)
		}

		return into, from
	}
	seeded := time.Now()
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `CREATE TABLE seed (n INTEGER PRIMARY KEY, id TEXT, at TEXT)`); err != nil {
			return err
		}
		put, err := tx.PrepareContext(t.Context(), `INSERT INTO seed VALUES ($1, $2, $3)`)
		if err != nil {
			return err
		}
		defer put.Close()
		for n := 1; n <= jobs; n++ {
			if _, err := put.ExecContext(t.Context(), n, fmt.Sprintf("%032x", uint64(n)*0x9e3779b97f4a7c15),
				ts(first.Add(time.Duration(n)*step))); err != nil {
				return err
			}
		}
		for table, id := range map[string]string{"leases": "id", "job_history": "lease_id", "job_usage": "lease_id"} {
			into, from := columns(tx, table, id)
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO `+table+` (`+into+`) SELECT `+from+
				` FROM seed AS s JOIN `+table+` AS x ON x.`+id+` = $1`, template); err != nil {
				return fmt.Errorf("%s: %w", table, err)
			}
		}
		for _, stmt := range []string{
			`INSERT INTO job_identities (job_id, internal_id) SELECT 'j' || n, -n FROM seed`,
			`INSERT INTO run_pull_request_reads (repository_id, run_id, read_at) SELECT 5, n, at FROM seed WHERE n % 5 = 0`,
			`INSERT INTO run_pull_requests (repository_id, run_id, number, base_repository_id)
				SELECT 5, n, 1 + n % 900, 5 FROM seed WHERE n % 5 = 0`,
			`INSERT INTO alert_outbox (id, rule_name, destination, lease_id, alert_condition, payload, state, next_at, created_at)
				SELECT 'a' || n, 'r', 'd', id, 'failed', '{}', 'sent', at, at FROM seed WHERE n % 100 = 0`,
			`DROP TABLE seed`,
		} {
			if _, err := tx.ExecContext(t.Context(), stmt); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Logf("seeded %d jobs in %s", jobs, time.Since(seeded))

	l := limitsOf(t, a, config.JobHistoryPolicy{Retention: 90 * 24 * time.Hour})
	began := time.Now()
	preview, err := a.PreviewJobHistory(t.Context(), l)
	if err != nil {
		t.Fatalf("PreviewJobHistory: %v", err)
	}
	t.Logf("preview: %d of %d jobs in %s", preview.Jobs, jobs, time.Since(began))

	left := int(preview.Jobs)
	for _, size := range []int{10, 25, 50} {
		began = time.Now()
		ids, err := a.TrimmableJobs(t.Context(), l, size*100)
		if err != nil {
			t.Fatalf("TrimmableJobs: %v", err)
		}
		listed := time.Since(began)
		var took []time.Duration
		deleted, freed := 0, 0
		for start := 0; start < len(ids); start += size {
			began = time.Now()
			out, err := a.TrimJobs(t.Context(), l, ids[start:min(start+size, len(ids))])
			if err != nil {
				t.Fatalf("TrimJobs: %v", err)
			}
			took = append(took, time.Since(began))
			deleted, freed = deleted+out.Jobs, freed+out.Identities
		}
		if want := min(size*100, left); len(ids) != want || deleted != want {
			t.Errorf("listed %d jobs and deleted %d, want %d", len(ids), deleted, want)
		}
		if left -= deleted; len(took) == 0 {
			break
		}
		slices.Sort(took)
		slow := 0
		for _, d := range took {
			if d > 50*time.Millisecond {
				slow++
			}
		}
		t.Logf("%d a batch: listed %d in %s; a batch took %s at the median, %s at p99, %s at most, %d of %d "+
			"over 50ms; %d ids", size, len(ids), listed, took[len(took)/2], took[len(took)*99/100],
			took[len(took)-1], slow, len(took), freed)
	}

	var took []time.Duration
	for more := true; more; {
		began = time.Now()
		if more, err = a.TrimRunRecords(t.Context(), l, 500); err != nil {
			t.Fatalf("TrimRunRecords: %v", err)
		}
		took = append(took, time.Since(began))
	}
	last := took[len(took)-1]
	slices.Sort(took)
	t.Logf("run records, 500 a batch: %d batches, %s at the median, %s at most, %s the last", len(took),
		took[len(took)/2], took[len(took)-1], last)
}

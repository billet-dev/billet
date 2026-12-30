package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// keep90 is the retention these tests set, with usage exported nowhere.
var keep90 = config.JobHistoryPolicy{Retention: 90 * 24 * time.Hour}

// trimFleet is a ledger whose clock the test moves, standing at now.
func trimFleet(t *testing.T) (*Allocator, *time.Time) {
	t.Helper()

	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	return retentionFleet(t, &now), &now
}

// oldJob is a finished job with every row a job can have, carrying the scheduler id
// billet minted for it, or none when id is zero.
func oldJob(t *testing.T, a *Allocator, id int64) string {
	t.Helper()

	lease := busyLease(t, a)
	runSQL(t, a, `UPDATE job_history SET request_id = $1 WHERE lease_id = $2`, id, lease.ID)
	runSQL(t, a, `UPDATE leases SET request_id = $1 WHERE id = $2`, id, lease.ID)
	usage := measuredUsage()
	usage.Destinations = fullDestinations()
	series := &UsageSeries{Codec: UsageSeriesCodec, Data: []byte{0, 1, 2}}
	if err := a.RecordLeaseUsage(t.Context(), lease.ID, lease.Epoch, usage, series); err != nil {
		t.Fatalf("RecordLeaseUsage: %v", err)
	}
	if err := a.RecordGuestReport(t.Context(), lease.ID, lease.Epoch, aGuestReport()); err != nil {
		t.Fatalf("RecordGuestReport: %v", err)
	}
	if err := a.Release(t.Context(), lease.ID, lease.Epoch, PhaseDone); err != nil {
		t.Fatalf("Release: %v", err)
	}

	return lease.ID
}

func runSQL(t *testing.T, a *Allocator, stmt string, args ...any) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), stmt, args...)

		return err
	}); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

func rowsOf(t *testing.T, a *Allocator, query string, args ...any) int {
	t.Helper()

	var n int
	if err := a.db.View(t.Context(), func(q querier) error {
		return q.QueryRowContext(t.Context(), query, args...).Scan(&n)
	}); err != nil {
		t.Fatalf("%s: %v", query, err)
	}

	return n
}

// mint gives a GitHub job its scheduler id.
func mintID(t *testing.T, a *Allocator, job string) int64 {
	t.Helper()

	var id int64
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		if err := state.WriteQueries(tx).InsertJobIdentity(t.Context(), job); err != nil {
			return err
		}
		var err error
		id, err = state.ReadQueries(tx).ReadJobIdentity(t.Context(), job)

		return err
	}); err != nil {
		t.Fatalf("mint %s: %v", job, err)
	}

	return id
}

// limitsOf is what policy lets go now.
func limitsOf(t *testing.T, a *Allocator, policy config.JobHistoryPolicy) JobHistoryLimits {
	t.Helper()

	l, err := a.JobHistoryLimits(t.Context(), policy)
	if err != nil {
		t.Fatalf("JobHistoryLimits: %v", err)
	}

	return l
}

// trimAll deletes what l lets go, as the control plane does, and holds the preview to it.
func trimAll(t *testing.T, a *Allocator, l JobHistoryLimits) TrimmedJobs {
	t.Helper()

	preview, err := a.PreviewJobHistory(t.Context(), l)
	if err != nil {
		t.Fatalf("PreviewJobHistory: %v", err)
	}
	ids, err := a.TrimmableJobs(t.Context(), l, 1000)
	if err != nil {
		t.Fatalf("TrimmableJobs: %v", err)
	}
	out, err := a.TrimJobs(t.Context(), l, ids)
	if err != nil {
		t.Fatalf("TrimJobs: %v", err)
	}
	if int64(out.Jobs) != preview.Jobs || !out.Oldest.Equal(preview.Oldest) || !out.Newest.Equal(preview.Newest) {
		t.Errorf("the preview said %d jobs from %s to %s, and the trim took %d from %s to %s", preview.Jobs,
			preview.Oldest, preview.Newest, out.Jobs, out.Oldest, out.Newest)
	}

	return out
}

// leaseTables is every table of the schema with a row per lease, read from the schema
// itself so a table added later is asked about.
func leaseTables(t *testing.T, a *Allocator) []string {
	t.Helper()

	query := `SELECT m.name FROM sqlite_master AS m JOIN pragma_table_info(m.name) AS c ON c.name = 'lease_id'
	           WHERE m.type = 'table' ORDER BY m.name`
	if testingPostgres() {
		query = `SELECT table_name FROM information_schema.columns
		          WHERE column_name = 'lease_id' AND table_schema = current_schema() ORDER BY table_name`
	}
	var out []string
	if err := a.db.View(t.Context(), func(q querier) error {
		rows, err := q.QueryContext(t.Context(), query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			out = append(out, name)
		}

		return rows.Err()
	}); err != nil {
		t.Fatalf("list the tables naming a lease: %v", err)
	}
	if len(out) < 15 {
		t.Fatalf("only %d tables name a lease (%v), so the schema was not read", len(out), out)
	}

	return out
}

// A JOB PAST THE RETENTION GOES WHOLE AND ONE INSIDE IT STAYS WHOLE: no table still
// of a job's own names the deleted lease, the newer job's rows are all there, and what went is recorded.
func TestAJobPastTheHistoryRetentionGoesWhole(t *testing.T) {
	a, now := trimFleet(t)
	old := oldJob(t, a, mintID(t, a, "old"))
	*now = now.Add(60 * 24 * time.Hour)
	recent := oldJob(t, a, mintID(t, a, "recent"))
	*now = now.Add(40 * 24 * time.Hour)

	// What a host that measures records beside these, and one job of these tests does not.
	for _, lease := range []string{old, recent} {
		for _, stmt := range []string{
			`INSERT INTO job_run_windows (lease_id, started_at, result_at, revision, readable) VALUES ($1, 's', 'r', 1, 0)`,
			`INSERT INTO job_destination_openings (lease_id, width_seconds, row_count, packed) VALUES ($1, 1, 1, 'p')`,
			`INSERT INTO job_guest_memory (lease_id, kept_whole, samples) VALUES ($1, 1, 1)`,
			`INSERT INTO job_egress (lease_id, node, recorded_at, listed, report) VALUES ($1, 'n', 'r', 1, '{}')`,
			`INSERT INTO job_test_results (lease_id, recorded_at, codec, encoded_bytes, data) VALUES ($1, 'r', 1, 1, 'd')`,
			`INSERT INTO lease_runner_ends (lease_id, cause, runner_id, ended_at) VALUES ($1, 'removed', 1, 'r')`,
		} {
			runSQL(t, a, stmt, lease)
		}
	}

	// Kept past a job by a retention or a use of its own, and settled before it goes.
	elsewhere := map[string]bool{"alert_marks": true, "alert_outbox": true, "force_destroy_target": true,
		"lease_holds": true, "stranded_recoveries": true, "pending_completions": true, "pool_runners": true,
		"pool_slot_identities": true, "usage_confirmed": true}
	tables := leaseTables(t, a)
	before := map[string]int{}
	for _, table := range tables {
		before[table] = rowsOf(t, a, `SELECT COUNT(*) FROM `+table+` WHERE lease_id = $1`, recent)
	}
	for _, table := range tables {
		if elsewhere[table] {
			continue
		}
		if n := rowsOf(t, a, `SELECT COUNT(*) FROM `+table+` WHERE lease_id = $1`, old); n == 0 {
			t.Errorf("the old job has no row in %s, so this proves nothing of it: seed one, and trim it", table)
		}
	}

	out := trimAll(t, a, limitsOf(t, a, keep90))
	if out.Jobs != 1 {
		t.Fatalf("deleted %d jobs, want the old one alone", out.Jobs)
	}
	for _, table := range tables {
		if n := rowsOf(t, a, `SELECT COUNT(*) FROM `+table+` WHERE lease_id = $1`, old); n != 0 {
			t.Errorf("%s still names the deleted lease in %d rows", table, n)
		}
		if n := rowsOf(t, a, `SELECT COUNT(*) FROM `+table+` WHERE lease_id = $1`, recent); n != before[table] {
			t.Errorf("%s has %d rows of the newer job, had %d", table, n, before[table])
		}
	}
	if n := rowsOf(t, a, `SELECT COUNT(*) FROM leases`); n != 1 {
		t.Errorf("%d leases left, want the newer job's alone", n)
	}

	trims, err := a.db.JobHistoryTrims(t.Context())
	if err != nil {
		t.Fatalf("JobHistoryTrims: %v", err)
	}
	if trims.Jobs != 1 || trims.UsageThrough != 1 || !trims.LastAt.Equal(*now) {
		t.Errorf("recorded %+v, want one job through usage number 1 at %s", trims, *now)
	}
	if again := trimAll(t, a, limitsOf(t, a, keep90)); again.Jobs != 0 {
		t.Errorf("a second pass deleted %d jobs", again.Jobs)
	}
}

// WHAT SOMETHING STILL NEEDS STAYS, each by its own row, and goes once that row settles.
func TestAJobSomethingStillNeedsIsKept(t *testing.T) {
	const at = "2026-06-01T00:00:00Z"
	for name, tc := range map[string]struct{ hold, settle string }{
		"an open lease": {`UPDATE leases SET phase = 'custody' WHERE id = $1`,
			`UPDATE leases SET phase = 'done' WHERE id = $1`},
		"no finish": {`UPDATE job_history SET finished_at = '' WHERE lease_id = $1`,
			`UPDATE job_history SET finished_at = '` + at + `' WHERE lease_id = $1`},
		"no usage number": {`UPDATE job_history SET usage_seq = 0 WHERE lease_id = $1`,
			`UPDATE job_history SET usage_seq = 1 WHERE lease_id = $1`},
		"a pool runner": {`INSERT INTO pool_runners (lease_id, tier, launch_request_id, runner_name, status, updated_at)
			VALUES ($1, 'small', -900, 'r', 'retired', '` + at + `')`,
			`DELETE FROM pool_runners WHERE lease_id = $1`},
		"a completion": {`INSERT INTO pending_completions (tier, request_id, result, lease_id)
			VALUES ('small', -900, 'succeeded', $1)`, `DELETE FROM pending_completions WHERE lease_id = $1`},
		"a hold": {`INSERT INTO lease_holds (lease_id, tier, held_at, until_at) VALUES ($1, 'small', 'a', 'b')`,
			`UPDATE lease_holds SET ended_at = 'c' WHERE lease_id = $1`},
		"a recovery": {`INSERT INTO stranded_recoveries
			(repo, run_id, run_attempt, tier, lease_id, job_name, ended_at, state, created_at)
			VALUES ('o/r', 1, 1, 'small', $1, 'j', 'e', 'rerunning', 'c')`,
			`UPDATE stranded_recoveries SET state = 'rerun' WHERE lease_id = $1`},
		"a cancelling recovery": {`INSERT INTO stranded_recoveries
			(repo, run_id, run_attempt, tier, lease_id, job_name, ended_at, state, created_at)
			VALUES ('o/r', 1, 1, 'small', $1, 'j', 'e', 'cancelling', 'c')`,
			`UPDATE stranded_recoveries SET state = 'rerun' WHERE lease_id = $1`},
		"a force-destroy": {`INSERT INTO force_destroy_target
			(generation, lease_id, tier, node, run_id, scheduler_request, phase, state, detail)
			VALUES (1, $1, 'small', 'n', '1', 1, 'busy', 'pending', '')`,
			`UPDATE force_destroy_target SET state = 'destroyed' WHERE lease_id = $1`},
		"an alert": {`INSERT INTO alert_outbox
			(id, rule_name, destination, lease_id, alert_condition, payload, state, next_at, created_at)
			VALUES ('a', 'r', 'd', $1, 'failed', '{}', 'pending', 'n', 'c')`,
			`UPDATE alert_outbox SET state = 'sent' WHERE lease_id = $1`},
	} {
		t.Run(name, func(t *testing.T) {
			a, now := trimFleet(t)
			lease := oldJob(t, a, 0)
			*now = now.Add(100 * 24 * time.Hour)
			l := limitsOf(t, a, keep90)

			// LISTED BEFORE THE ROW THAT HOLDS IT, as a pass overtaken by one is: the deleting
			// transaction asks again.
			runSQL(t, a, tc.hold, lease)
			out, err := a.TrimJobs(t.Context(), l, []string{lease})
			if err != nil || out.Jobs != 0 {
				t.Fatalf("the batch deleted %d jobs (%v), want it kept", out.Jobs, err)
			}
			if out := trimAll(t, a, l); out.Jobs != 0 {
				t.Fatalf("the pass deleted %d jobs, want it kept", out.Jobs)
			}
			runSQL(t, a, tc.settle, lease)
			if out := trimAll(t, a, l); out.Jobs != 1 {
				t.Fatalf("once settled, the pass deleted %d jobs, want 1", out.Jobs)
			}
		})
	}
}

// AN ID GIVEN TO A FINISHED JOB IS NEVER GIVEN AGAIN. The lowest id stays whatever its
// age, and so does each open work names, while the ids of jobs that never took a lease go
// with those made after them.
func TestATrimNeverFreesASchedulerIDForReuse(t *testing.T) {
	a, now := trimFleet(t)
	mintID(t, a, "never-ran")
	kept := mintID(t, a, "kept-assignment")
	runSQL(t, a, `INSERT INTO kept_assignments (target, scale_set_id, job_id, request_id, received_at)
		VALUES ('o', 1, 'kept-assignment', $1, 'x')`, kept)
	completing := mintID(t, a, "completing")
	runSQL(t, a, `INSERT INTO pending_completions (tier, request_id, result, lease_id)
		VALUES ('small', $1, 'succeeded', 'gone')`,
		completing)
	running := mintID(t, a, "running")
	open := busyLease(t, a)
	runSQL(t, a, `UPDATE leases SET request_id = $1 WHERE id = $2`, running, open.ID)
	pooled := mintID(t, a, "pooled")
	runSQL(t, a, `INSERT INTO pool_runners (lease_id, tier, launch_request_id, runner_name, status, updated_at)
		VALUES ('elsewhere', 'small', $1, 'r', 'idle', 'x')`, pooled)
	mintID(t, a, "completing-by-job")
	runSQL(t, a, `INSERT INTO pending_completions (tier, request_id, result, job_id, lease_id)
		VALUES ('small', 900, 'succeeded', 'completing-by-job', 'gone-too')`)
	taken := mintID(t, a, "taken")
	runSQL(t, a, `INSERT INTO pool_runners
		(lease_id, tier, launch_request_id, actual_request_id, job_id, runner_name, status, updated_at)
		VALUES ('elsewhere-2', 'small', 901, $1, '', 'r2', 'busy', 'x')`, taken)
	mintID(t, a, "taken-by-job")
	runSQL(t, a, `INSERT INTO pool_runners (lease_id, tier, launch_request_id, job_id, runner_name, status, updated_at)
		VALUES ('elsewhere-3', 'small', 902, 'taken-by-job', 'r3', 'busy', 'x')`)
	oldJob(t, a, mintID(t, a, "old"))
	lowest := mintID(t, a, "lowest")
	oldJob(t, a, lowest)
	*now = now.Add(100 * 24 * time.Hour)

	out := trimAll(t, a, limitsOf(t, a, keep90))
	if out.Jobs != 2 || out.Identities != 2 {
		t.Errorf("deleted %d jobs and %d ids, want 2 and the 2 nothing needs", out.Jobs, out.Identities)
	}
	for job, want := range map[string]int{"never-ran": 0, "old": 0, "kept-assignment": 1, "completing": 1,
		"running": 1, "pooled": 1, "completing-by-job": 1, "taken": 1, "taken-by-job": 1, "lowest": 1} {
		if n := rowsOf(t, a, `SELECT COUNT(*) FROM job_identities WHERE job_id = $1`, job); n != want {
			t.Errorf("%s has %d ids, want %d", job, n, want)
		}
	}
	if next := mintID(t, a, "next"); next != lowest-1 {
		t.Errorf("the next id is %d, want %d: one a finished job never had", next, lowest-1)
	}
}

// AN ID MADE AFTER A DELETED JOB'S STAYS, of a job and of a pool slot alike: it may be one
// GitHub offered and no lease has yet, which nothing else in the ledger names.
func TestATrimLeavesTheSchedulerIDsMadeSince(t *testing.T) {
	a, now := trimFleet(t)
	slot := func(lease string) int64 {
		var id int64
		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			if err := state.WriteQueries(tx).InsertPoolSlotIdentity(t.Context(), lease); err != nil {
				return err
			}
			var err error
			id, err = state.ReadQueries(tx).ReadPoolSlotIdentity(t.Context(), lease)

			return err
		}); err != nil {
			t.Fatalf("mint a slot's id: %v", err)
		}

		return id
	}
	slot("free")
	open := busyLease(t, a)
	slot(open.ID)
	completing := slot("completing")
	runSQL(t, a, `INSERT INTO pending_completions (tier, request_id, result, lease_id)
		VALUES ('small', $1, 'succeeded', 'gone')`,
		completing)
	slot("completing-lease")
	runSQL(t, a, `INSERT INTO pending_completions (tier, request_id, result, lease_id)
		VALUES ('small', 903, 'succeeded', 'completing-lease')`)
	launched := slot("launched")
	runSQL(t, a, `INSERT INTO pool_runners (lease_id, tier, launch_request_id, runner_name, status, updated_at)
		VALUES ('elsewhere', 'small', $1, 'r', 'idle', 'x')`, launched)
	taken := slot("taken")
	runSQL(t, a, `INSERT INTO pool_runners
		(lease_id, tier, launch_request_id, actual_request_id, runner_name, status, updated_at)
		VALUES ('elsewhere-2', 'small', 904, $1, 'r2', 'busy', 'x')`, taken)
	slot("pooled")
	runSQL(t, a, `INSERT INTO pool_runners (lease_id, tier, launch_request_id, runner_name, status, updated_at)
		VALUES ('pooled', 'small', 905, 'r3', 'idle', 'x')`)
	oldJob(t, a, mintID(t, a, "old"))
	mintID(t, a, "waiting")
	slot("waiting-slot")
	mintID(t, a, "newest")
	*now = now.Add(100 * 24 * time.Hour)

	if out := trimAll(t, a, limitsOf(t, a, keep90)); out.Jobs != 1 || out.Identities != 2 {
		t.Errorf("deleted %d jobs and %d ids, want 1 and the 2 made up to it that nothing needs", out.Jobs,
			out.Identities)
	}
	for id, want := range map[string]int{"old": 0, "waiting": 1, "newest": 1} {
		if n := rowsOf(t, a, `SELECT COUNT(*) FROM job_identities WHERE job_id = $1`, id); n != want {
			t.Errorf("job %s has %d ids, want %d", id, n, want)
		}
	}
	for lease, want := range map[string]int{"free": 0, open.ID: 1, "completing": 1, "completing-lease": 1,
		"launched": 1, "taken": 1, "pooled": 1, "waiting-slot": 1} {
		if n := rowsOf(t, a, `SELECT COUNT(*) FROM pool_slot_identities WHERE lease_id = $1`, lease); n != want {
			t.Errorf("slot %s has %d ids, want %d", lease, n, want)
		}
	}
}

// AGE IS COUNTED FROM THE FINISH, NOT THE QUEUE, and a failed job is as old as any; what
// two batches deleted is recorded as one sum, the furthest of each.
func TestAgeIsFromTheFinishAndBatchesAddUp(t *testing.T) {
	a, now := trimFleet(t)
	first, second, third, late := oldJob(t, a, 0), oldJob(t, a, 0), oldJob(t, a, 0), oldJob(t, a, 0)
	runSQL(t, a, `UPDATE leases SET phase = 'failed' WHERE id = $1`, first)
	runSQL(t, a, `UPDATE job_history SET finished_at = $1 WHERE lease_id = $2`, ts(now.Add(time.Hour)), second)
	runSQL(t, a, `UPDATE job_history SET finished_at = $1 WHERE lease_id = $2`, ts(now.Add(2*time.Hour)), third)
	began := *now
	*now = now.Add(100 * 24 * time.Hour)
	runSQL(t, a, `UPDATE job_history SET finished_at = $1 WHERE lease_id = $2`, ts(now.Add(-10*24*time.Hour)), late)
	l := limitsOf(t, a, keep90)
	trimmedFirst := *now

	// THE HIGHEST IN THE MIDDLE, so a maximum that is only the first batch's, or the
	// last's, shows.
	for _, lease := range []string{second, third, late, first} {
		if _, err := a.TrimJobs(t.Context(), l, []string{lease}); err != nil {
			t.Fatalf("TrimJobs: %v", err)
		}
		*now = now.Add(time.Minute)
	}
	if n := rowsOf(t, a, `SELECT COUNT(*) FROM job_history WHERE lease_id = $1`, late); n != 1 {
		t.Error("a job that finished ten days ago went, for when it was queued")
	}
	trims, err := a.db.JobHistoryTrims(t.Context())
	if err != nil {
		t.Fatalf("JobHistoryTrims: %v", err)
	}
	want := state.JobHistoryTrims{Jobs: 3, FirstAt: trimmedFirst, LastAt: trimmedFirst.Add(3 * time.Minute),
		FinishedThrough: began.Add(2 * time.Hour), UsageThrough: 3}
	if trims != want {
		t.Errorf("recorded %+v, want %+v", trims, want)
	}
}

// ONE BATCH IS SUMMED WHOLE, whichever of its jobs is read first: the range of finishes,
// the lowest of billet's own ids beside a job GitHub numbered, and the furthest usage.
func TestABatchIsSummedWhicheverJobComesFirst(t *testing.T) {
	for name, order := range map[string][]int{"as made": {0, 1, 2}, "reversed": {2, 1, 0}, "mixed": {1, 2, 0}} {
		t.Run(name, func(t *testing.T) {
			a, now := trimFleet(t)
			began := *now
			var made, ids []string
			for i, request := range []int64{mintID(t, a, "high"), mintID(t, a, "low"), 77} {
				lease := oldJob(t, a, request)
				runSQL(t, a, `UPDATE job_history SET finished_at = $1 WHERE lease_id = $2`,
					ts(began.Add(time.Duration(i)*time.Hour)), lease)
				made = append(made, lease)
			}
			mintID(t, a, "newest")
			for _, i := range order {
				ids = append(ids, made[i])
			}
			*now = now.Add(100 * 24 * time.Hour)
			l := limitsOf(t, a, keep90)
			preview, err := a.PreviewJobHistory(t.Context(), l)
			if err != nil {
				t.Fatalf("PreviewJobHistory: %v", err)
			}
			out, err := a.TrimJobs(t.Context(), l, ids)
			if err != nil {
				t.Fatalf("TrimJobs: %v", err)
			}
			last := began.Add(2 * time.Hour)
			if out.Jobs != 3 || out.Identities != 2 || !out.Oldest.Equal(began) || !out.Newest.Equal(last) {
				t.Errorf("deleted %+v, want 3 jobs and 2 ids from %s to %s", out, began, last)
			}
			if !preview.Oldest.Equal(began) || !preview.Newest.Equal(last) {
				t.Errorf("the preview is from %s to %s, want %s to %s", preview.Oldest, preview.Newest, began, last)
			}
			if trims, err := a.db.JobHistoryTrims(t.Context()); err != nil || trims.UsageThrough != 3 {
				t.Errorf("recorded %+v (%v), want usage through 3", trims, err)
			}
		})
	}
}

// ConfirmUsage ASKS THE LEDGER ITSELF: a place of another history confirms nothing.
func TestAConfirmationOfAnotherHistoryIsRefused(t *testing.T) {
	a, now := trimFleet(t)
	oldJob(t, a, 0)
	place, err := a.db.UsageRecordAt(t.Context(), 1)
	if err != nil {
		t.Fatalf("UsageRecordAt: %v", err)
	}
	for name, c := range map[string]state.UsageConfirmed{
		"another lease": {Sequence: 1, LeaseID: "other", Mark: place.Mark, ConfirmedAt: *now},
		"another mark":  {Sequence: 1, LeaseID: place.LeaseID, Mark: "other", ConfirmedAt: *now},
		"no record":     {Sequence: 2, LeaseID: place.LeaseID, Mark: place.Mark, ConfirmedAt: *now},
	} {
		if err := a.db.ConfirmUsage(t.Context(), c); !errors.Is(err, state.ErrNoUsageRecord) {
			t.Errorf("%s: %v, want ErrNoUsageRecord", name, err)
		}
	}
	if c, err := a.db.UsageConfirmed(t.Context()); err != nil || c != (state.UsageConfirmed{}) {
		t.Errorf("a refused confirmation left %+v (%v)", c, err)
	}
}

// THE LOWEST ID MAY BE A POOL SLOT'S: the two tables count together, so neither is
// emptied past the other's lowest.
func TestAPoolSlotsLowestIDIsKeptToo(t *testing.T) {
	a, now := trimFleet(t)
	first := mintID(t, a, "job")
	lease := oldJob(t, a, first)
	second := first - 1
	runSQL(t, a, `INSERT INTO pool_slot_identities (lease_id, internal_id) VALUES ($1, $2)`, lease, second)
	runSQL(t, a, `UPDATE job_history SET request_id = $1 WHERE lease_id = $2`, second, lease)
	*now = now.Add(100 * 24 * time.Hour)

	if out := trimAll(t, a, limitsOf(t, a, keep90)); out.Jobs != 1 || out.Identities != 1 {
		t.Fatalf("deleted %d jobs and %d ids, want 1 and the job's own", out.Jobs, out.Identities)
	}
	if next := mintID(t, a, "next"); next != second-1 {
		t.Errorf("the next id is %d, want %d", next, second-1)
	}
}

// A JOB GITHUB NUMBERED SAYS NOTHING ABOUT billet's OWN IDS, so its trim deletes none.
func TestAPositiveRequestIDTrimsNoSchedulerID(t *testing.T) {
	a, now := trimFleet(t)
	mintID(t, a, "one")
	mintID(t, a, "two")
	oldJob(t, a, 77)
	*now = now.Add(100 * 24 * time.Hour)
	if out := trimAll(t, a, limitsOf(t, a, keep90)); out.Jobs != 1 || out.Identities != 0 {
		t.Errorf("deleted %d jobs and %d ids, want 1 and none", out.Jobs, out.Identities)
	}
}

// WHERE USAGE IS EXPORTED, NOTHING GOES BEFORE IT IS CONFIRMED, and then only what lies
// below the confirmed record, which itself stays so the cursor can be resumed from.
func TestAnExportedDeploymentKeepsWhatNoExportConfirmed(t *testing.T) {
	exported := config.JobHistoryPolicy{Retention: keep90.Retention, Exported: true}
	a, now := trimFleet(t)
	jobs := []string{oldJob(t, a, 0), oldJob(t, a, 0), oldJob(t, a, 0)}
	*now = now.Add(100 * 24 * time.Hour)

	l := limitsOf(t, a, exported)
	if l.Hold != HoldUsageUnconfirmed {
		t.Fatalf("hold %q before any confirmation, want %q", l.Hold, HoldUsageUnconfirmed)
	}
	if out := trimAll(t, a, l); out.Jobs != 0 {
		t.Fatalf("deleted %d jobs no export confirmed", out.Jobs)
	}

	place, err := a.db.UsageRecordAt(t.Context(), 2)
	if err != nil {
		t.Fatalf("UsageRecordAt: %v", err)
	}
	if err := a.db.ConfirmUsage(t.Context(), state.UsageConfirmed{Sequence: 2, LeaseID: place.LeaseID,
		Mark: place.Mark, ConfirmedAt: *now}); err != nil {
		t.Fatalf("ConfirmUsage: %v", err)
	}

	// ONE SECOND PAST ITS TERM a confirmation holds everything again, and at it, nothing.
	confirmed := *now
	*now = confirmed.Add(UsageConfirmedFor + time.Second)
	if l := limitsOf(t, a, exported); l.Hold != HoldUsageStale {
		t.Errorf("hold %q past the confirmation's term, want %q", l.Hold, HoldUsageStale)
	} else if ids, err := a.TrimmableJobs(t.Context(), l, 10); err != nil || len(ids) != 0 {
		t.Errorf("listed %d jobs on a stale confirmation (%v)", len(ids), err)
	} else if out, err := a.TrimJobs(t.Context(), l, jobs); err != nil || out.Jobs != 0 {
		t.Errorf("deleted %d jobs on a stale confirmation (%v)", out.Jobs, err)
	}
	*now = confirmed.Add(UsageConfirmedFor)

	l = limitsOf(t, a, exported)
	if l.Hold != "" {
		t.Fatalf("hold %q at the confirmation's term, want none", l.Hold)
	}
	preview, err := a.PreviewJobHistory(t.Context(), l)
	if err != nil {
		t.Fatalf("PreviewJobHistory: %v", err)
	}
	if preview.Aged != 3 || preview.Unconfirmed != 1 || preview.Jobs != 1 {
		t.Errorf("the preview counts %d old, %d unconfirmed and %d to go, want 3, 1 and 1", preview.Aged,
			preview.Unconfirmed, preview.Jobs)
	}
	// TAKEN BACK DURING THE PASS: the deleting transaction asks again.
	one, err := a.db.UsageRecordAt(t.Context(), 1)
	if err != nil {
		t.Fatalf("UsageRecordAt: %v", err)
	}
	for _, c := range []struct {
		state.UsageConfirmed
		want int
	}{
		{state.UsageConfirmed{Sequence: 1, LeaseID: one.LeaseID, Mark: one.Mark, ConfirmedAt: *now}, 0},
		{state.UsageConfirmed{Sequence: 2, LeaseID: place.LeaseID, Mark: place.Mark, ConfirmedAt: *now}, 1},
	} {
		if err := a.db.ConfirmUsage(t.Context(), c.UsageConfirmed); err != nil {
			t.Fatalf("ConfirmUsage: %v", err)
		}
		if out, err := a.TrimJobs(t.Context(), l, jobs); err != nil || out.Jobs != c.want {
			t.Errorf("confirmed to %d, the batch deleted %d jobs (%v), want %d", c.Sequence, out.Jobs, err, c.want)
		}
	}
	for i, want := range []int{0, 1, 1} {
		if n := rowsOf(t, a, `SELECT COUNT(*) FROM job_history WHERE lease_id = $1`, jobs[i]); n != want {
			t.Errorf("job %d has %d rows, want %d", i+1, n, want)
		}
	}
	if _, err := a.db.UsageRecordAt(t.Context(), 2); err != nil {
		t.Errorf("the confirmed record is gone: %v", err)
	}
}

// A CODEBUILD JOB WAITS FOR ITS REGISTRATION TO BE SWEPT: every path, cleanly, a month
// after the job finished. Another backend's job never waits for one.
func TestACodeBuildJobWaitsForItsRegistrationsSweep(t *testing.T) {
	day := 24 * time.Hour
	regionOf := func(path string) string {
		if path == "" {
			return ""
		}

		return "us-west-2"
	}
	for name, tc := range map[string]struct {
		// sweeps is path to when it was swept, counted from the job's finish; an error
		// beside it is a pass that stopped.
		sweeps map[string]time.Duration
		failed string
		nodes  []string
		// region is where the nodes stage, the sweeps' own where empty.
		region string
		want   int
		held   string
	}{
		"every path swept":              {sweeps: map[string]time.Duration{"/a": 31 * day, "/b": 40 * day}, nodes: []string{"/a", "/b"}, want: 1, held: "/a in us-west-2 was last swept on"},
		"swept until now":               {sweeps: map[string]time.Duration{"/a": 99 * day}, nodes: []string{"/a"}, want: 1},
		"swept in another region":       {sweeps: map[string]time.Duration{"/a": 99 * day}, nodes: []string{"/a"}, region: "us-east-1", held: "/a in us-east-1 was never swept"},
		"one path never swept":          {sweeps: map[string]time.Duration{"/a": 31 * day}, nodes: []string{"/a", "/b"}, held: `/b in us-west-2 was never swept`},
		"one path swept too soon":       {sweeps: map[string]time.Duration{"/a": 40 * day, "/b": 29 * day}, nodes: []string{"/a", "/b"}, held: "/b in us-west-2 was last swept on"},
		"the first path swept too soon": {sweeps: map[string]time.Duration{"/a": 29 * day, "/b": 40 * day}, nodes: []string{"/a", "/b"}, held: "/a in us-west-2 was last swept on"},
		"one pass stopped":              {sweeps: map[string]time.Duration{"/a": 40 * day, "/b": 40 * day}, failed: "/b", nodes: []string{"/a", "/b"}, held: `/b in us-west-2 stopped on an error`},
		"a host naming no path":         {sweeps: map[string]time.Duration{"/a": 40 * day, "": 40 * day}, nodes: []string{"/a", ""}, held: `host "cb-1" has not said`},
		"a path moved off, swept":       {sweeps: map[string]time.Duration{"/a": 40 * day, "/b": 31 * day}, nodes: []string{"/a"}, want: 1, held: "/b in us-west-2 was last swept on"},
		"a path moved off too soon":     {sweeps: map[string]time.Duration{"/a": 40 * day, "/b": 29 * day}, nodes: []string{"/a"}, held: "/b in us-west-2 was last swept on"},
		"no host at all":                {},
	} {
		t.Run(name, func(t *testing.T) {
			a, now := trimFleet(t)
			cloud, local := oldJob(t, a, 0), oldJob(t, a, 0)
			runSQL(t, a, `UPDATE job_history SET chosen_provider = 'codebuild' WHERE lease_id = $1`, cloud)
			byLease := oldJob(t, a, 0)
			runSQL(t, a, `UPDATE job_history SET chosen_provider = '' WHERE lease_id = $1`, byLease)
			runSQL(t, a, `UPDATE leases SET chosen_provider = 'codebuild' WHERE id = $1`, byLease)
			runSQL(t, a, `UPDATE leases SET chosen_provider = '' WHERE id = $1`, cloud)
			finished := *now
			for i, path := range tc.nodes {
				region := regionOf(path)
				if tc.region != "" {
					region = tc.region
				}
				if err := registerSweepingNode(t, a, fmt.Sprintf("cb-%d", i), region, path); err != nil {
					t.Fatalf("register: %v", err)
				}
			}
			for path, after := range tc.sweeps {
				failure := ""
				if path == tc.failed && tc.failed != "" {
					failure = "stopped"
				}
				runSQL(t, a, `INSERT INTO credential_sweeps
					(region, path, swept_at, removed, removed_total, kept, unaccounted, foreign_names, error)
					VALUES ($1, $2, $3, 0, 0, 0, 0, 0, $4)`, regionOf(path), path, ts(finished.Add(after)), failure)
			}
			*now = now.Add(100 * day)

			l := limitsOf(t, a, keep90)
			if (tc.held == "") != (l.CodeBuildHeld == "") || !strings.Contains(l.CodeBuildHeld, tc.held) {
				t.Errorf("held as %q, want %q", l.CodeBuildHeld, tc.held)
			}
			trimAll(t, a, l)
			if n := rowsOf(t, a, `SELECT COUNT(*) FROM job_history WHERE lease_id = $1`, cloud); n != 1-tc.want {
				t.Errorf("the codebuild job has %d rows, want %d", n, 1-tc.want)
			}
			if n := rowsOf(t, a, `SELECT COUNT(*) FROM leases WHERE id = $1`, byLease); n != 1-tc.want {
				t.Errorf("the job only its lease says ran on codebuild has %d rows, want %d", n, 1-tc.want)
			}
			if n := rowsOf(t, a, `SELECT COUNT(*) FROM job_history WHERE lease_id = $1`, local); n != 0 {
				t.Errorf("the docker job waited for a codebuild sweep")
			}
		})
	}
}

// WHAT IS KEPT BY RUN GOES BY ITS OWN AGE, an unsettled row never.
func TestOldRunsRecordsGo(t *testing.T) {
	a, now := trimFleet(t)
	*now = now.Add(100 * 24 * time.Hour)
	old, recent := ts(now.Add(-91*24*time.Hour)), ts(now.Add(-89*24*time.Hour))
	for run, at := range map[int]string{1: old, 2: recent} {
		runSQL(t, a, `INSERT INTO run_pull_request_reads (repository_id, run_id, read_at) VALUES (5, $1, $2)`, run, at)
		runSQL(t, a, `INSERT INTO run_pull_requests (repository_id, run_id, number, base_repository_id)
			VALUES (5, $1, 9, 5)`, run)
	}
	for run, row := range map[int][2]string{1: {"rerun", old}, 2: {"rerun", recent}, 3: {"rerunning", ""}} {
		runSQL(t, a, `INSERT INTO stranded_recoveries
			(repo, run_id, run_attempt, tier, lease_id, job_name, ended_at, state, created_at, settled_at)
			VALUES ('o/r', $1, 1, 'small', 'l', 'j', 'e', $2, 'c', $3)`, run, row[0], row[1])
		runSQL(t, a, `INSERT INTO job_reruns (repo, run_id, run_attempt, kind, state, created_at, settled_at)
			VALUES ('o/r', $1, 1, 'k', $2, 'c', $3)`, run, row[0], row[1])
	}
	runSQL(t, a, `UPDATE stranded_recoveries SET settled_at = $1 WHERE run_id = 3`, old)
	runSQL(t, a, `INSERT INTO stranded_recoveries
		(repo, run_id, run_attempt, tier, lease_id, job_name, ended_at, state, created_at)
		VALUES ('o/r', 4, 1, 'small', 'l', 'j', 'e', 'rerun', 'c')`)
	held := limitsOf(t, a, keep90)
	held.Hold = HoldUsageStale
	if _, err := a.TrimRunRecords(t.Context(), held, 10); err != nil {
		t.Fatalf("TrimRunRecords: %v", err)
	}
	if n := rowsOf(t, a, `SELECT COUNT(*) FROM job_reruns`); n != 3 {
		t.Errorf("a held retention left %d re-runs of 3", n)
	}
	runSQL(t, a, `INSERT INTO run_pull_request_reads (repository_id, run_id, read_at) VALUES (4, 1, $1)`, old)
	// ONE RUN A BATCH: its pull requests go with its own read, never another's.
	for i, want := range []struct {
		more bool
		pull int
	}{{true, 2}, {true, 1}, {false, 1}} {
		more, err := a.TrimRunRecords(t.Context(), limitsOf(t, a, keep90), 1)
		if err != nil || more != want.more {
			t.Fatalf("batch %d says more is %v (%v), want %v", i, more, err, want.more)
		}
		if n := rowsOf(t, a, `SELECT COUNT(*) FROM run_pull_requests`); n != want.pull {
			t.Errorf("after batch %d, %d pull requests are left, want %d", i, n, want.pull)
		}
	}
	for table, want := range map[string]int{"run_pull_request_reads": 1, "run_pull_requests": 1,
		"stranded_recoveries": 3, "job_reruns": 2} {
		if n := rowsOf(t, a, `SELECT COUNT(*) FROM `+table); n != want {
			t.Errorf("%s has %d rows, want %d", table, n, want)
		}
		if n := rowsOf(t, a, `SELECT COUNT(*) FROM `+table+` WHERE run_id = 1`); n != 0 {
			t.Errorf("%s still has the old run", table)
		}
	}
}

// EITHER RECORD ALONE SAYS THERE MAY BE MORE, with no pull request's read to say it.
func TestEachRunRecordSaysThereMayBeMore(t *testing.T) {
	for table, insert := range map[string]string{
		"stranded_recoveries": `INSERT INTO stranded_recoveries
			(repo, run_id, run_attempt, tier, lease_id, job_name, ended_at, state, created_at, settled_at)
			VALUES ('o/r', $1, 1, 'small', 'l', 'j', 'e', 'rerun', 'c', $2)`,
		"job_reruns": `INSERT INTO job_reruns (repo, run_id, run_attempt, kind, state, created_at, settled_at)
			VALUES ('o/r', $1, 1, 'k', 'rerun', 'c', $2)`,
	} {
		t.Run(table, func(t *testing.T) {
			a, now := trimFleet(t)
			for run := 1; run <= 2; run++ {
				runSQL(t, a, insert, run, ts(*now))
			}
			*now = now.Add(100 * 24 * time.Hour)
			for i, want := range []bool{true, true, false} {
				if more, err := a.TrimRunRecords(t.Context(), limitsOf(t, a, keep90), 1); err != nil || more != want {
					t.Errorf("batch %d says more is %v (%v), want %v", i, more, err, want)
				}
			}
		})
	}
}

// A POLICY WITHOUT A RETENTION LETS NOTHING GO: it is an error, never a cutoff of now.
func TestNoRetentionIsNoCutoff(t *testing.T) {
	a, _ := trimFleet(t)
	for _, d := range []time.Duration{0, config.MinJobHistoryRetention - time.Second} {
		if _, err := a.JobHistoryLimits(t.Context(), config.JobHistoryPolicy{Retention: d}); err == nil ||
			!strings.Contains(err.Error(), "is under") {
			t.Errorf("a retention of %s: %v, want refused as under the least", d, err)
		}
	}
}

// THE RULE IS ONE RULE: the count, the list and the deleting transaction ask the same.
func TestTheTrimsRuleIsOneRule(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("../state/queries/jobhistoryretention.sql")
	if err != nil {
		t.Fatalf("read the queries: %v", err)
	}
	rules := regexp.MustCompile(`(?s)JOIN leases AS l ON l\.id = h\.lease_id\n( WHERE .*?a\.state = 'pending'\))`).
		FindAllStringSubmatch(string(raw), -1)
	if len(rules) != 3 {
		t.Fatalf("found the rule %d times, want 3", len(rules))
	}
	for _, r := range rules[1:] {
		if r[1] != rules[0][1] {
			t.Errorf("the rule differs:\n%s\n\nwant\n%s", r[1], rules[0][1])
		}
	}
}

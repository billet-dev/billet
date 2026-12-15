package alloc

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// keptRunWindow is the row the ledger holds for a lease's run window, and whether it holds one, read
// straight from the table so a reader that dropped a column cannot hide it.
func keptRunWindow(t *testing.T, a *Allocator, leaseID string) (LeaseRunWindow, bool) {
	t.Helper()

	var (
		out                                         = LeaseRunWindow{LeaseID: leaseID}
		readable                                    int64
		span, covered, innerSpan, innerCovered, cpu sql.NullInt64
	)
	err := a.db.View(t.Context(), func(q querier) error {
		return q.QueryRowContext(t.Context(), `SELECT started_at, result_at, readable, span_ns, covered_ns,
			inner_span_ns, inner_covered_ns, inner_cpu_us FROM job_run_windows WHERE lease_id = $1`, leaseID).
			Scan(&out.StartedAt, &out.ResultAt, &readable, &span, &covered, &innerSpan, &innerCovered, &cpu)
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return LeaseRunWindow{}, false
	case err != nil:
		t.Fatalf("read the run window of %s: %v", leaseID, err)
	}
	w := &out.Window
	w.Readable, w.Inner = readable == 1, innerSpan.Valid
	w.Span, w.Covered = time.Duration(span.Int64), time.Duration(covered.Int64)
	w.InnerSpan, w.InnerCovered, w.InnerCPUMicros = time.Duration(innerSpan.Int64), time.Duration(innerCovered.Int64),
		cpu.Int64

	return out, true
}

// finishJobs gives each lease's history GitHub's result at at.
func finishJobs(t *testing.T, a *Allocator, at time.Time, leases ...string) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, lease := range leases {
			if _, err := tx.ExecContext(t.Context(), `UPDATE job_history SET result = 'succeeded', result_at = $1
				WHERE lease_id = $2`, ts(at), lease); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("finish the jobs: %v", err)
	}
}

// aRunWindow is a readable run window with whole intervals inside it, every figure distinct.
func aRunWindow() JobRunWindow {
	return JobRunWindow{Readable: true, Span: 300 * time.Second, Covered: 299 * time.Second, Inner: true,
		InnerSpan: 295 * time.Second, InnerCovered: 294 * time.Second, InnerCPUMicros: 412_000_000}
}

// A RUN WINDOW IS KEPT ONLY BESIDE ITS SERIES, FOR THE WINDOW ITS JOB'S HISTORY HOLDS: a lease with no series
// kept, or whose history holds another window, keeps none; an unreadable series and one with nothing inside
// its window keep their NULLs; and a row derived again for its history's new window replaces the old one.
func TestARunWindowIsKeptOnlyBesideItsSeriesForItsHistorysWindow(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	writeDetailRows(t, a, []detailRow{
		{lease: leaseNamed(1), started: base, series: true},
		{lease: leaseNamed(2), started: base, series: true},
		{lease: leaseNamed(3), started: base},
		{lease: leaseNamed(4), started: base, series: true},
		{lease: leaseNamed(5), started: base, series: true},
	})
	end := base.Add(5 * time.Minute)
	finishJobs(t, a, end, leaseNamed(1), leaseNamed(2), leaseNamed(3), leaseNamed(4), leaseNamed(5))

	nothingInside := JobRunWindow{Readable: true, Span: 7 * time.Second, Covered: 7 * time.Second}
	batch := []LeaseRunWindow{
		{LeaseID: leaseNamed(1), StartedAt: ts(base), ResultAt: ts(end), Window: aRunWindow()},
		{LeaseID: leaseNamed(2), StartedAt: ts(base), ResultAt: ts(end.Add(time.Second)), Window: aRunWindow()},
		{LeaseID: leaseNamed(3), StartedAt: ts(base), ResultAt: ts(end), Window: aRunWindow()},
		{LeaseID: leaseNamed(4), StartedAt: ts(base), ResultAt: ts(end), Window: JobRunWindow{}},
		{LeaseID: leaseNamed(5), StartedAt: ts(base), ResultAt: ts(end), Window: nothingInside},
	}
	n, err := a.RecordJobRunWindows(t.Context(), batch)
	if err != nil || n != 3 {
		t.Fatalf("RecordJobRunWindows = %d, %v; want the three beside a series for their history's window", n, err)
	}
	for _, want := range []LeaseRunWindow{batch[0], batch[3], batch[4]} {
		if got, ok := keptRunWindow(t, a, want.LeaseID); !ok || got != want {
			t.Errorf("lease %s kept %+v (%t), want %+v", want.LeaseID, got, ok, want)
		}
	}
	for _, lease := range []string{leaseNamed(2), leaseNamed(3)} {
		if got, ok := keptRunWindow(t, a, lease); ok {
			t.Errorf("lease %s kept %+v; its history holds another window, or it has no series", lease, got)
		}
	}

	// ITS HISTORY'S NEW WINDOW, derived again, replaces the row for the old one.
	later := end.Add(time.Minute)
	finishJobs(t, a, later, leaseNamed(1))
	again := LeaseRunWindow{LeaseID: leaseNamed(1), StartedAt: ts(base), ResultAt: ts(later), Window: nothingInside}
	if n, err := a.RecordJobRunWindows(t.Context(), []LeaseRunWindow{again}); err != nil || n != 1 {
		t.Fatalf("RecordJobRunWindows (again) = %d, %v; want it kept", n, err)
	}
	if got, ok := keptRunWindow(t, a, leaseNamed(1)); !ok || got != again {
		t.Errorf("lease 1 kept %+v (%t), want the new window's %+v", got, ok, again)
	}

	if _, err := a.RecordJobRunWindows(t.Context(), make([]LeaseRunWindow, MaxRunWindowBatch+1)); err == nil {
		t.Error("a batch over the bound was written")
	}
	if _, err := a.RecordJobRunWindows(t.Context(), []LeaseRunWindow{{LeaseID: "has a space", StartedAt: ts(base),
		ResultAt: ts(end)}}); err == nil || !strings.Contains(err.Error(), "does not fit") {
		t.Errorf("a lease id the record cannot hold was written: %v", err)
	}
	for name, w := range map[string]JobRunWindow{
		"figures where unreadable": {Span: time.Second},
		"inner figures with none":  {Readable: true, InnerCPUMicros: 1},
		"a negative figure":        {Readable: true, Span: -time.Second},
	} {
		if _, err := a.RecordJobRunWindows(t.Context(), []LeaseRunWindow{{LeaseID: leaseNamed(4),
			StartedAt: ts(base), ResultAt: ts(end), Window: w}}); err == nil {
			t.Errorf("%s was written", name)
		}
	}
}

// THE SWEEP READS EVERY SERIES WHOSE RUN WINDOW IS DUE, IN LEASE ORDER AFTER ITS CURSOR, AND NO OTHER'S BYTES:
// a job with no result is not due, nor one with a row for its window; one whose row is for another window
// is; and a series the ledger does not hold as base64 is said unreadable, never a page refused.
func TestRunWindowsDuePageInLeaseOrder(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	var rows []detailRow
	for i := 1; i <= 6; i++ {
		rows = append(rows, detailRow{lease: leaseNamed(i), started: base, series: true})
	}
	writeDetailRows(t, a, rows)
	end := base.Add(5 * time.Minute)
	finishJobs(t, a, end, leaseNamed(1), leaseNamed(3), leaseNamed(4), leaseNamed(5), leaseNamed(6))
	if _, err := a.RecordJobRunWindows(t.Context(), []LeaseRunWindow{
		{LeaseID: leaseNamed(3), StartedAt: ts(base), ResultAt: ts(end), Window: aRunWindow()},
		{LeaseID: leaseNamed(4), StartedAt: ts(base), ResultAt: ts(end), Window: aRunWindow()},
	}); err != nil {
		t.Fatalf("RecordJobRunWindows: %v", err)
	}
	finishJobs(t, a, end.Add(time.Minute), leaseNamed(4))
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_series SET series = 'not base64!' WHERE lease_id = $1`,
			leaseNamed(6))
		return err
	}); err != nil {
		t.Fatalf("spoil a series: %v", err)
	}

	var (
		got, lasts []string
		after      string
	)
	for {
		read, err := a.RunWindowsDue(t.Context(), after, 2)
		page, last := read.Due, read.Last
		if err != nil {
			t.Fatalf("RunWindowsDue: %v", err)
		}
		if last == "" {
			break
		}
		lasts = append(lasts, last)
		for _, p := range page {
			got = append(got, p.LeaseID)
			wantEnd := end
			if p.LeaseID == leaseNamed(4) {
				wantEnd = end.Add(time.Minute)
			}
			if p.StartedAt != ts(base) || p.ResultAt != ts(wantEnd) || !p.From.Equal(base) || !p.To.Equal(wantEnd) {
				t.Errorf("lease %s's window read back %q to %q (%v to %v)", p.LeaseID, p.StartedAt, p.ResultAt,
					p.From, p.To)
			}
			spoiled := p.LeaseID == leaseNamed(6)
			if p.Unreadable != spoiled || (!spoiled && (p.Codec != 3 || string(p.Data) != "series of "+p.LeaseID)) {
				t.Errorf("lease %s's series read back %+v", p.LeaseID, p)
			}
		}
		after = last
	}

	want := []string{leaseNamed(1), leaseNamed(4), leaseNamed(5), leaseNamed(6)}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("due %v, want %v", got, want)
	}
	// A PAGE IS OF SERIES, THOSE NOT DUE AMONG THEM: two a page.
	wantLasts := []string{leaseNamed(2), leaseNamed(4), leaseNamed(6)}
	if strings.Join(lasts, ",") != strings.Join(wantLasts, ",") {
		t.Errorf("pages ended at %v, want %v", lasts, wantLasts)
	}
}

// THE DETAIL PAGE READS A KEPT RUN WINDOW IN PLACE OF ITS SERIES, and the series where none is kept for the
// job's own window.
func TestTheDetailPageReadsAKeptRunWindowAndNotItsSeries(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	writeDetailRows(t, a, []detailRow{
		{lease: leaseNamed(1), started: base, series: true},
		{lease: leaseNamed(2), started: base.Add(time.Minute), series: true},
		{lease: leaseNamed(3), started: base.Add(2 * time.Minute), series: true},
	})
	end := base.Add(time.Hour)
	finishJobs(t, a, end, leaseNamed(1), leaseNamed(2), leaseNamed(3))
	unreadable := LeaseRunWindow{LeaseID: leaseNamed(3), StartedAt: ts(base.Add(2 * time.Minute)), ResultAt: ts(end)}
	if _, err := a.RecordJobRunWindows(t.Context(), []LeaseRunWindow{
		{LeaseID: leaseNamed(1), StartedAt: ts(base), ResultAt: ts(end), Window: aRunWindow()},
		{LeaseID: leaseNamed(2), StartedAt: ts(base.Add(time.Minute)), ResultAt: ts(end), Window: aRunWindow()},
		unreadable,
	}); err != nil {
		t.Fatalf("RecordJobRunWindows: %v", err)
	}
	// Lease 2's history moves on, so its row is for a window it no longer holds.
	finishJobs(t, a, end.Add(time.Minute), leaseNamed(2))
	// NOT BASE64, so a page that read lease 1's series at all would fail on it.
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_series SET series = 'not base64!' WHERE lease_id = $1`,
			leaseNamed(1))
		return err
	}); err != nil {
		t.Fatalf("spoil a series: %v", err)
	}

	seen := map[string]bool{}
	if err := a.JobDetails(t.Context(), base.Add(-time.Hour), base.Add(time.Hour), func(d *JobDetail) error {
		seen[d.LeaseID] = true
		window, err := d.RunWindow()
		if err != nil {
			return err
		}
		series, err := d.Series()
		if err != nil {
			return err
		}
		switch d.LeaseID {
		case leaseNamed(1):
			if window == nil || *window != aRunWindow() || series != nil {
				t.Errorf("a kept window read %+v and series %v, want %+v alone", window, series != nil, aRunWindow())
			}
		case leaseNamed(2):
			if window != nil || series == nil || string(series.Data) != "series of "+d.LeaseID {
				t.Errorf("a window for another window read %+v and series %v, want the series", window, series)
			}
		case leaseNamed(3):
			if window == nil || *window != (JobRunWindow{}) || series != nil {
				t.Errorf("a kept unreadable window read %+v and series %v, want it alone", window, series != nil)
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("JobDetails: %v", err)
	}
	if len(seen) != 3 {
		t.Errorf("visited %v, want all three", seen)
	}
}

// A RUN WINDOW NEVER OUTLIVES ITS SERIES: retiring a job's series takes the window beside it, and a newer
// job's stays.
func TestARunWindowIsRetiredWithItsSeries(t *testing.T) {
	now := time.Now().UTC()
	a := retentionFleet(t, &now)

	old := detailedJob(t, a, detail{usageAt: cutoff.Add(-time.Hour), finished: true})
	recent := detailedJob(t, a, detail{usageAt: cutoff.Add(time.Hour), finished: true})
	end := now.Add(time.Minute)
	finishJobs(t, a, end, old.ID, recent.ID)
	var rows []LeaseRunWindow
	for _, lease := range []*Lease{old, recent} {
		job, err := a.Job(t.Context(), lease.ID)
		if err != nil {
			t.Fatalf("Job: %v", err)
		}
		rows = append(rows, LeaseRunWindow{LeaseID: lease.ID, StartedAt: job.StartedAt, ResultAt: ts(end),
			Window: aRunWindow()})
	}
	if n, err := a.RecordJobRunWindows(t.Context(), rows); err != nil || n != 2 {
		t.Fatalf("RecordJobRunWindows = %d, %v; want both kept", n, err)
	}

	ids, err := a.JobsWithRetirableSeries(t.Context(), cutoff, 10)
	if err != nil {
		t.Fatalf("JobsWithRetirableSeries: %v", err)
	}
	if _, err := a.RetireJobSeries(t.Context(), ids); err != nil {
		t.Fatalf("RetireJobSeries: %v", err)
	}
	if got, ok := keptRunWindow(t, a, old.ID); ok {
		t.Errorf("a retired series's window stayed: %+v", got)
	}
	if _, ok := keptRunWindow(t, a, recent.ID); !ok {
		t.Error("a job inside the retention lost its window")
	}
}

// A ROW WRITTEN THE LEDGER CANNOT READ BACK AS ONE WINDOW IS AN ERROR NAMING ITS LEASE, never a window read
// as another: inner figures some of which are missing.
func TestARunWindowWithSomeInnerFiguresIsRefused(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	writeDetailRows(t, a, []detailRow{{lease: leaseNamed(1), started: base, series: true}})
	finishJobs(t, a, base.Add(time.Hour), leaseNamed(1))

	d := &JobDetail{LeaseID: leaseNamed(1)}
	if err := a.JobDetails(t.Context(), base.Add(-time.Hour), base.Add(time.Hour), func(got *JobDetail) error {
		d = got

		return nil
	}); err != nil {
		t.Fatalf("JobDetails: %v", err)
	}
	if d.row == nil {
		t.Fatal("the job's detail was not visited")
	}
	d.row.HasWindow, d.row.WindowReadable = 1, 1
	d.row.WindowSpanNs = sql.NullInt64{Int64: 1, Valid: true}
	d.row.WindowCoveredNs = sql.NullInt64{Int64: 1, Valid: true}
	d.row.WindowInnerSpanNs = sql.NullInt64{Int64: 1, Valid: true}
	if _, err := d.RunWindow(); err == nil || !strings.Contains(err.Error(), leaseNamed(1)) {
		t.Errorf("a window with one inner figure read back: %v", err)
	}

	d.row.WindowInnerSpanNs = sql.NullInt64{}
	d.row.WindowSpanNs = sql.NullInt64{}
	if _, err := d.RunWindow(); err == nil || !strings.Contains(err.Error(), leaseNamed(1)) {
		t.Errorf("a readable window with no span read back: %v", err)
	}
}

// A WINDOW WRITTEN TWICE IS KEPT ONCE: a sweep and a backfill that both read a lease as due write it once
// between them, and the second write counts nothing.
func TestARunWindowWrittenTwiceIsKeptOnce(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	writeDetailRows(t, a, []detailRow{{lease: leaseNamed(1), started: base, series: true}})
	end := base.Add(time.Hour)
	finishJobs(t, a, end, leaseNamed(1))

	row := []LeaseRunWindow{{LeaseID: leaseNamed(1), StartedAt: ts(base), ResultAt: ts(end), Window: aRunWindow()}}
	if n, err := a.RecordJobRunWindows(t.Context(), row); err != nil || n != 1 {
		t.Fatalf("RecordJobRunWindows = %d, %v; want it kept", n, err)
	}
	if n, err := a.RecordJobRunWindows(t.Context(), row); err != nil || n != 0 {
		t.Errorf("the same window again = %d, %v; want nothing counted", n, err)
	}
}

// A ROW OF ANOTHER REVISION IS NO ROW: the detail page reads the series beside it, the sweep finds the lease
// due, and the row this revision derives replaces it.
func TestARunWindowOfAnotherRevisionIsDerivedAgain(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	writeDetailRows(t, a, []detailRow{{lease: leaseNamed(1), started: base, series: true}})
	end := base.Add(time.Hour)
	finishJobs(t, a, end, leaseNamed(1))
	row := LeaseRunWindow{LeaseID: leaseNamed(1), StartedAt: ts(base), ResultAt: ts(end), Window: aRunWindow()}
	if _, err := a.RecordJobRunWindows(t.Context(), []LeaseRunWindow{row}); err != nil {
		t.Fatalf("RecordJobRunWindows: %v", err)
	}
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_run_windows SET revision = $1`, RunWindowRevision+1)
		return err
	}); err != nil {
		t.Fatalf("make the row another revision's: %v", err)
	}

	// read is what the detail page reads of the lease: its window and whether its series came with it.
	read := func() (*JobRunWindow, bool) {
		var (
			window *JobRunWindow
			series bool
			seen   bool
		)
		if err := a.JobDetails(t.Context(), base.Add(-time.Hour), base.Add(time.Hour), func(d *JobDetail) error {
			seen = true
			var err error
			if window, err = d.RunWindow(); err != nil {
				return err
			}
			s, err := d.Series()
			series = s != nil

			return err
		}); err != nil {
			t.Fatalf("JobDetails: %v", err)
		}
		if !seen {
			t.Fatal("the detail page did not visit the lease")
		}

		return window, series
	}

	if window, series := read(); window != nil || !series {
		t.Errorf("another revision's row read %+v and series %t, want the series", window, series)
	}
	page, err := a.RunWindowsDue(t.Context(), "", 10)
	if err != nil || len(page.Due) != 1 || page.Due[0].LeaseID != leaseNamed(1) {
		t.Fatalf("RunWindowsDue = %+v, %v; want the lease due again", page.Due, err)
	}
	if n, err := a.RecordJobRunWindows(t.Context(), []LeaseRunWindow{row}); err != nil || n != 1 {
		t.Errorf("this revision's row = %d, %v; want it to replace the other's", n, err)
	}
	// REPLACED, NOT ONLY WRITTEN: the row is this revision's, read in place of the series, and nothing is due.
	if window, series := read(); window == nil || *window != row.Window || series {
		t.Errorf("after the replacement the page read %+v and series %t, want the row alone", window, series)
	}
	if page, err := a.RunWindowsDue(t.Context(), "", 10); err != nil || len(page.Due) != 0 || !page.End {
		t.Errorf("after the replacement %d are due (%v, end %t), want none and the end", len(page.Due), err, page.End)
	}
}

// A SERIES NOT DUE IS NOT READ: the page's own rows carry no bytes and no codec for a lease with no result or
// with a row for its window, so its blob is never read.
func TestAPageReadsNoSeriesThatIsNotDue(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	writeDetailRows(t, a, []detailRow{
		{lease: leaseNamed(1), started: base, series: true},
		{lease: leaseNamed(2), started: base, series: true},
		{lease: leaseNamed(3), started: base, series: true},
	})
	end := base.Add(time.Hour)
	finishJobs(t, a, end, leaseNamed(2), leaseNamed(3))
	if _, err := a.RecordJobRunWindows(t.Context(), []LeaseRunWindow{{LeaseID: leaseNamed(3), StartedAt: ts(base),
		ResultAt: ts(end), Window: aRunWindow()}}); err != nil {
		t.Fatalf("RecordJobRunWindows: %v", err)
	}

	if err := a.db.View(t.Context(), func(q querier) error {
		rows, err := state.ReadQueries(q).ListJobRunWindowPage(t.Context(), ledgerdb.ListJobRunWindowPageParams{
			MaxRows: 10, Revision: RunWindowRevision, MaxEncoded: maxEncodedSeries})
		if err != nil {
			return err
		}
		if len(rows) != 3 {
			t.Fatalf("the page held %d rows, want the three series", len(rows))
		}
		for _, r := range rows {
			wantDue := r.LeaseID == leaseNamed(2)
			if (r.Due == 1) != wantDue || (r.Series != "") != wantDue || (r.Codec != 0) != wantDue {
				t.Errorf("lease %s: due %d, codec %d, %d bytes of series; want the series only where due",
					r.LeaseID, r.Due, r.Codec, len(r.Series))
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("read a page: %v", err)
	}
}

// A ROW FOR A START ITS HISTORY NO LONGER HOLDS IS NO ROW, as one for another result is: the detail page reads
// the series, the sweep finds the lease due, a late write for the old start keeps nothing, and the write for
// the new start replaces it.
func TestARunWindowForAnotherStartIsDerivedAgain(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	writeDetailRows(t, a, []detailRow{{lease: leaseNamed(1), started: base, series: true}})
	end := base.Add(time.Hour)
	finishJobs(t, a, end, leaseNamed(1))
	old := LeaseRunWindow{LeaseID: leaseNamed(1), StartedAt: ts(base), ResultAt: ts(end), Window: aRunWindow()}
	if n, err := a.RecordJobRunWindows(t.Context(), []LeaseRunWindow{old}); err != nil || n != 1 {
		t.Fatalf("RecordJobRunWindows = %d, %v", n, err)
	}
	moved := base.Add(time.Second)
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_history SET started_at = $1 WHERE lease_id = $2`, ts(moved),
			leaseNamed(1))
		return err
	}); err != nil {
		t.Fatalf("move the start: %v", err)
	}

	visited := false
	if err := a.JobDetails(t.Context(), base.Add(-time.Hour), base.Add(time.Hour), func(d *JobDetail) error {
		visited = true
		window, err := d.RunWindow()
		if err != nil {
			return err
		}
		series, err := d.Series()
		if window != nil || series == nil {
			t.Errorf("a row for the old start read %+v and series %v, want the series", window, series != nil)
		}

		return err
	}); err != nil || !visited {
		t.Fatalf("JobDetails: %v (visited %t)", err, visited)
	}
	page, err := a.RunWindowsDue(t.Context(), "", 10)
	if err != nil || len(page.Due) != 1 || page.Due[0].StartedAt != ts(moved) {
		t.Fatalf("RunWindowsDue = %+v, %v; want the lease due for its new start", page.Due, err)
	}
	fresh := LeaseRunWindow{LeaseID: leaseNamed(1), StartedAt: ts(moved), ResultAt: ts(end), Window: aRunWindow()}
	if n, err := a.RecordJobRunWindows(t.Context(), []LeaseRunWindow{fresh}); err != nil || n != 1 {
		t.Errorf("the write for the new start = %d, %v; want it to replace the old", n, err)
	}
	// A LATE WRITE FOR THE OLD START, a pass that read the lease before it moved, keeps nothing over the new.
	if n, err := a.RecordJobRunWindows(t.Context(), []LeaseRunWindow{old}); err != nil || n != 0 {
		t.Errorf("a late write for the old start = %d, %v; want nothing kept", n, err)
	}
	if got, ok := keptRunWindow(t, a, leaseNamed(1)); !ok || got != fresh {
		t.Errorf("kept %+v (%t), want %+v", got, ok, fresh)
	}
}

// A BATCH NAMING A LEASE TWICE IS REFUSED before it takes the writer slot, as both engines would not answer it
// alike; and a row whose inner intervals cover under a microsecond is refused, its CPU a division by zero.
func TestARunWindowBatchIsRefusedWhatNoEngineAnswersAlike(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	writeDetailRows(t, a, []detailRow{{lease: leaseNamed(1), started: base, series: true}})
	end := base.Add(time.Hour)
	finishJobs(t, a, end, leaseNamed(1))
	row := LeaseRunWindow{LeaseID: leaseNamed(1), StartedAt: ts(base), ResultAt: ts(end), Window: aRunWindow()}

	if _, err := a.RecordJobRunWindows(t.Context(), []LeaseRunWindow{row, row}); err == nil ||
		!strings.Contains(err.Error(), "twice") {
		t.Errorf("a batch naming a lease twice answered %v", err)
	}
	if _, ok := keptRunWindow(t, a, leaseNamed(1)); ok {
		t.Error("a refused batch kept a row")
	}

	tiny := row
	tiny.Window = JobRunWindow{Readable: true, Span: 900, Covered: 900, Inner: true, InnerSpan: 900,
		InnerCovered: 900, InnerCPUMicros: 1}
	if _, err := a.RecordJobRunWindows(t.Context(), []LeaseRunWindow{tiny}); err == nil {
		t.Error("a row whose inner intervals cover 900 ns was kept")
	}
}

// A SERIES LONGER THAN ANY A NODE SENDS IS NOT READ BY THE SWEEP: its text never comes back, and it is said
// unreadable, so a damaged row cannot make a page allocate past its bound.
func TestAnOversizedSeriesIsNotRead(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	writeDetailRows(t, a, []detailRow{
		{lease: leaseNamed(1), started: base, series: true},
		{lease: leaseNamed(2), started: base, series: true},
	})
	finishJobs(t, a, base.Add(time.Hour), leaseNamed(1), leaseNamed(2))
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE job_series SET series = $1 WHERE lease_id = $2`,
			strings.Repeat("A", maxEncodedSeries+4), leaseNamed(2))
		return err
	}); err != nil {
		t.Fatalf("damage a series: %v", err)
	}

	if err := a.db.View(t.Context(), func(q querier) error {
		rows, err := state.ReadQueries(q).ListJobRunWindowPage(t.Context(), ledgerdb.ListJobRunWindowPageParams{
			MaxRows: 10, Revision: RunWindowRevision, MaxEncoded: maxEncodedSeries})
		if err != nil {
			return err
		}
		for _, r := range rows {
			big := r.LeaseID == leaseNamed(2)
			if (r.Oversized == 1) != big || (big && r.Series != "") || (!big && r.Series == "") {
				t.Errorf("lease %s: oversized %d, %d bytes of series", r.LeaseID, r.Oversized, len(r.Series))
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("read a page: %v", err)
	}
	page, err := a.RunWindowsDue(t.Context(), "", 10)
	if err != nil || len(page.Due) != 2 {
		t.Fatalf("RunWindowsDue = %+v, %v", page.Due, err)
	}
	for _, p := range page.Due {
		if big := p.LeaseID == leaseNamed(2); p.Unreadable != big || (big && p.Data != nil) {
			t.Errorf("lease %s read unreadable %t with %d bytes", p.LeaseID, p.Unreadable, len(p.Data))
		}
	}
	if maxEncodedSeries < MaxUsageSeriesBytes*4/3 {
		t.Errorf("the bound %d is under the base64 of the largest series a node sends", maxEncodedSeries)
	}
}

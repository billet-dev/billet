package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// keptGuestMemory is the row the ledger holds for a lease's guest memory peak, and whether it holds one, read
// straight from the table so a reader that dropped a column cannot hide it.
func keptGuestMemory(t *testing.T, a *Allocator, leaseID string) (GuestMemory, bool) {
	t.Helper()

	var (
		m           GuestMemory
		whole       int64
		used, total sql.NullInt64
	)
	err := a.db.View(t.Context(), func(q querier) error {
		return q.QueryRowContext(t.Context(), `SELECT kept_whole, samples, peak_used_bytes, peak_total_bytes
			FROM job_guest_memory WHERE lease_id = $1`, leaseID).Scan(&whole, &m.Samples, &used, &total)
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return GuestMemory{}, false
	case err != nil:
		t.Fatalf("read the guest memory peak of %s: %v", leaseID, err)
	}
	if used.Valid != total.Valid {
		t.Fatalf("lease %s's peak has one of its sizes: used %v, total %v", leaseID, used, total)
	}
	m.KeptWhole, m.PeakUsedBytes, m.PeakTotalBytes = whole == 1, used.Int64, total.Int64

	return m, true
}

// wholeGuestReport is aGuestReport as a node that kept it whole sends it: its last batch seen and no restart.
func wholeGuestReport() GuestReport {
	r := aGuestReport()
	r.FinalSeen, r.NodeRestarted = true, false

	return r
}

// A REPORT'S MEMORY PEAK IS KEPT AS ITS NODE SENT IT, ONCE, WITH THE REPORT IT CAME WITH: a retry that
// carries another does not replace it, a retry carrying one after a report kept without one adds none, and a
// report sent without one keeps none.
func TestAGuestReportsMemoryPeakIsKeptAsSentWithItsReport(t *testing.T) {
	now := time.Now().UTC()
	a := retentionFleet(t, &now)

	lease := busyLease(t, a)
	report := wholeGuestReport()
	report.Memory = &GuestMemory{KeptWhole: true, Samples: 912, PeakUsedBytes: 7 << 30, PeakTotalBytes: 31 << 30}
	if err := a.RecordGuestReport(t.Context(), lease.ID, lease.Epoch, report); err != nil {
		t.Fatalf("RecordGuestReport: %v", err)
	}
	retry := wholeGuestReport()
	retry.Memory = &GuestMemory{Samples: 3, PeakUsedBytes: 1, PeakTotalBytes: 2}
	if err := a.RecordGuestReport(t.Context(), lease.ID, lease.Epoch, retry); err != nil {
		t.Fatalf("RecordGuestReport (retry): %v", err)
	}
	if got, ok := keptGuestMemory(t, a, lease.ID); !ok || got != *report.Memory {
		t.Errorf("kept %+v (%t), want the first report's %+v", got, ok, *report.Memory)
	}

	none := busyLease(t, a)
	if err := a.RecordGuestReport(t.Context(), none.ID, none.Epoch, aGuestReport()); err != nil {
		t.Fatalf("RecordGuestReport: %v", err)
	}
	if got, ok := keptGuestMemory(t, a, none.ID); ok {
		t.Errorf("a report sent with no memory peak kept %+v", got)
	}
	// THE PEAK GOES ONLY WITH THE REPORT THAT WAS KEPT: a retry's, beside a report kept without one, is not
	// that report's peak.
	late := wholeGuestReport()
	late.Memory = &GuestMemory{KeptWhole: true, Samples: 5, PeakUsedBytes: 1, PeakTotalBytes: 2}
	if err := a.RecordGuestReport(t.Context(), none.ID, none.Epoch, late); err != nil {
		t.Fatalf("RecordGuestReport (retry with a peak): %v", err)
	}
	if got, ok := keptGuestMemory(t, a, none.ID); ok {
		t.Errorf("a retry's peak was kept beside the report kept without one: %+v", got)
	}

	noPeak := busyLease(t, a)
	report = aGuestReport()
	report.Memory = &GuestMemory{Samples: 4}
	if err := a.RecordGuestReport(t.Context(), noPeak.ID, noPeak.Epoch, report); err != nil {
		t.Fatalf("RecordGuestReport: %v", err)
	}
	if got, ok := keptGuestMemory(t, a, noPeak.ID); !ok || got != (GuestMemory{Samples: 4}) {
		t.Errorf("a report whose samples said no peak kept %+v (%t), want its count and no peak", got, ok)
	}
}

// A MEMORY PEAK THE LEDGER COULD NOT KEEP FAITHFULLY REFUSES THE REPORT BEFORE ANYTHING IS WRITTEN.
func TestAGuestMemoryPeakThatIsNotAPartOfAWholeIsRefused(t *testing.T) {
	now := time.Now().UTC()
	a := quarantineFleet(t, &now)
	lease := busyLease(t, a)

	for name, c := range map[string]struct {
		m      GuestMemory
		adjust func(*GuestReport)
	}{
		"a negative count":         {m: GuestMemory{Samples: -1}},
		"used past its total":      {m: GuestMemory{Samples: 1, PeakUsedBytes: 3, PeakTotalBytes: 2}},
		"used with no total":       {m: GuestMemory{Samples: 1, PeakUsedBytes: 3}},
		"a negative used":          {m: GuestMemory{Samples: 1, PeakUsedBytes: -1, PeakTotalBytes: 2}},
		"a negative total":         {m: GuestMemory{Samples: 1, PeakTotalBytes: -2}},
		"a peak of no sample":      {m: GuestMemory{PeakUsedBytes: 1, PeakTotalBytes: 2}},
		"no bytes to read it from": {m: GuestMemory{Samples: 1}, adjust: func(r *GuestReport) { r.Data = nil }},
		"whole, its last batch missed": {m: GuestMemory{KeptWhole: true, Samples: 1},
			adjust: func(r *GuestReport) { r.FinalSeen = false }},
		"whole, its node restarted": {m: GuestMemory{KeptWhole: true, Samples: 1},
			adjust: func(r *GuestReport) { r.NodeRestarted = true }},
		"whole, nothing accepted": {m: GuestMemory{KeptWhole: true, Samples: 1},
			adjust: func(r *GuestReport) { r.Accepted = 0 }},
	} {
		report := wholeGuestReport()
		if c.adjust != nil {
			c.adjust(&report)
		}
		m := c.m
		report.Memory = &m
		if err := a.RecordGuestReport(t.Context(), lease.ID, lease.Epoch, report); err == nil ||
			!strings.Contains(err.Error(), "guest memory peak") {
			t.Errorf("%s: RecordGuestReport = %v, want the peak refused", name, err)
		}
	}
	if _, err := a.LeaseGuestReport(t.Context(), lease.ID); !errors.Is(err, ErrLeaseNotFound) {
		t.Errorf("a refused report was kept: %v", err)
	}

	// The control: the same report, whole, is kept.
	report := wholeGuestReport()
	report.Memory = &GuestMemory{KeptWhole: true, Samples: 1, PeakUsedBytes: 1, PeakTotalBytes: 2}
	if err := a.RecordGuestReport(t.Context(), lease.ID, lease.Epoch, report); err != nil {
		t.Errorf("a whole report with its peak was refused: %v", err)
	}
}

// writeGuestReports keeps a report for each lease, by the statement the detail fixtures use.
func writeGuestReports(t *testing.T, a *Allocator, leases ...string) {
	t.Helper()

	rows := make([]detailRow, 0, len(leases))
	for i, l := range leases {
		rows = append(rows, detailRow{lease: l, started: time.Date(2026, 12, 1, 0, i, 0, 0, time.UTC), guest: true})
	}
	writeDetailRows(t, a, rows)
}

func leaseNamed(i int) string { return fmt.Sprintf("%032x", i) }

// THE BACKFILL'S WRITE KEEPS A BATCH IN ONE STATEMENT, EACH ROW ONCE, AND ONLY BESIDE A REPORT STILL KEPT:
// a peak already kept stays, a lease whose report is gone keeps nothing, and no peak is kept as none.
func TestABatchOfGuestMemoryPeaksIsKeptOnlyBesideItsReports(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	writeGuestReports(t, a, leaseNamed(1), leaseNamed(2), leaseNamed(3))

	first := GuestMemory{KeptWhole: true, Samples: 10, PeakUsedBytes: 5, PeakTotalBytes: 9}
	if n, err := a.RecordGuestMemories(t.Context(), []LeaseGuestMemory{{LeaseID: leaseNamed(1), Memory: first}}); err != nil ||
		n != 1 {
		t.Fatalf("RecordGuestMemories = %d, %v; want one kept", n, err)
	}

	batch := []LeaseGuestMemory{
		{LeaseID: leaseNamed(1), Memory: GuestMemory{Samples: 1, PeakUsedBytes: 1, PeakTotalBytes: 1}},
		{LeaseID: leaseNamed(2), Memory: GuestMemory{KeptWhole: true, Samples: 1 << 40, PeakUsedBytes: 1 << 50,
			PeakTotalBytes: 1<<62 - 1}},
		{LeaseID: leaseNamed(3), Memory: GuestMemory{Samples: 7}},
		{LeaseID: leaseNamed(4), Memory: GuestMemory{Samples: 2, PeakUsedBytes: 1, PeakTotalBytes: 2}},
	}
	n, err := a.RecordGuestMemories(t.Context(), batch)
	if err != nil || n != 2 {
		t.Fatalf("RecordGuestMemories = %d, %v; want the two new beside a kept report", n, err)
	}

	for lease, want := range map[string]GuestMemory{leaseNamed(1): first, leaseNamed(2): batch[1].Memory,
		leaseNamed(3): batch[2].Memory} {
		if got, ok := keptGuestMemory(t, a, lease); !ok || got != want {
			t.Errorf("lease %s kept %+v (%t), want %+v", lease, got, ok, want)
		}
	}
	if got, ok := keptGuestMemory(t, a, leaseNamed(4)); ok {
		t.Errorf("a lease with no report kept %+v", got)
	}

	if _, err := a.RecordGuestMemories(t.Context(), make([]LeaseGuestMemory, MaxGuestMemoryBatch+1)); err == nil {
		t.Error("a batch over the bound was written")
	}
	if _, err := a.RecordGuestMemories(t.Context(), []LeaseGuestMemory{{LeaseID: "has a space",
		Memory: GuestMemory{Samples: 1}}}); err == nil || !strings.Contains(err.Error(), "does not fit") {
		t.Errorf("a lease id the record cannot hold was written: %v", err)
	}
}

// THE BACKFILL READS EVERY REPORT WITHOUT A PEAK, IN LEASE ORDER AFTER ITS CURSOR, AND NONE WITH ONE.
func TestGuestReportsWithoutMemoryPageInLeaseOrder(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	writeGuestReports(t, a, leaseNamed(5), leaseNamed(1), leaseNamed(3), leaseNamed(4), leaseNamed(2))
	if _, err := a.RecordGuestMemories(t.Context(), []LeaseGuestMemory{{LeaseID: leaseNamed(3),
		Memory: GuestMemory{Samples: 1}}}); err != nil {
		t.Fatalf("RecordGuestMemories: %v", err)
	}

	var (
		got, lasts []string
		after      string
	)
	for {
		page, last, err := a.GuestReportsWithoutMemory(t.Context(), after, 2)
		if err != nil {
			t.Fatalf("GuestReportsWithoutMemory: %v", err)
		}
		if last == "" {
			break
		}
		lasts = append(lasts, last)
		for _, p := range page {
			got = append(got, p.LeaseID)
			// The fixture's report: its bytes, five accepted, its last batch seen, no restart.
			if string(p.Data) != "report of "+p.LeaseID || p.Codec != 1 || p.Accepted != 5 || !p.FinalSeen ||
				p.NodeRestarted {
				t.Errorf("lease %s read back %+v", p.LeaseID, p)
			}
		}
		after = last
	}

	want := []string{leaseNamed(1), leaseNamed(2), leaseNamed(4), leaseNamed(5)}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("read %v, want %v", got, want)
	}
	// A PAGE IS OF REPORTS, THE KEPT ONE AMONG THEM: two a page, the third holding only the last.
	wantLasts := []string{leaseNamed(2), leaseNamed(4), leaseNamed(5)}
	if strings.Join(lasts, ",") != strings.Join(wantLasts, ",") {
		t.Errorf("pages ended at %v, want %v", lasts, wantLasts)
	}
}

// A REPORT WHOSE BYTES ARE NOT BASE64 IS READ AS NO BYTES, never a page refused: refusing it would stop every
// backfill at the same row, its neighbours with it.
func TestAReportThatIsNotBase64IsReadAsNoBytes(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writeDetailRows(t, a, []detailRow{
		{lease: leaseNamed(1), started: base, guest: true},
		{lease: leaseNamed(2), started: base, guest: true, notBase64Guest: true},
		{lease: leaseNamed(3), started: base, guest: true},
	})

	page, _, err := a.GuestReportsWithoutMemory(t.Context(), "", 10)
	if err != nil || len(page) != 3 {
		t.Fatalf("GuestReportsWithoutMemory = %d rows, %v; want all three", len(page), err)
	}
	for _, p := range page {
		bad := p.LeaseID == leaseNamed(2)
		if bad != (p.Data == nil) || bad != p.Unreadable {
			t.Errorf("lease %s read %q, unreadable %v", p.LeaseID, p.Data, p.Unreadable)
		}
	}
}

// THE DETAIL PAGE READS A KEPT PEAK IN PLACE OF ITS REPORT, and the report where none is kept.
func TestTheDetailPageReadsAKeptPeakAndNotItsReport(t *testing.T) {
	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	writeDetailRows(t, a, []detailRow{
		// NOT BASE64, so a page that read this report's row at all would fail on it.
		{lease: leaseNamed(1), started: base, guest: true, notBase64Guest: true},
		{lease: leaseNamed(2), started: base.Add(time.Minute), guest: true},
		{lease: leaseNamed(3), started: base.Add(2 * time.Minute), guest: true},
	})
	kept := GuestMemory{KeptWhole: true, Samples: 12, PeakUsedBytes: 3, PeakTotalBytes: 8}
	if _, err := a.RecordGuestMemories(t.Context(), []LeaseGuestMemory{{LeaseID: leaseNamed(1), Memory: kept},
		{LeaseID: leaseNamed(3), Memory: GuestMemory{Samples: 2}}}); err != nil {
		t.Fatalf("RecordGuestMemories: %v", err)
	}

	seen := map[string]bool{}
	if err := a.JobDetails(t.Context(), base.Add(-time.Hour), base.Add(time.Hour), func(d *JobDetail) error {
		seen[d.LeaseID] = true
		memory, err := d.GuestMemory()
		if err != nil {
			return err
		}
		guest, err := d.Guest()
		if err != nil {
			return err
		}
		switch d.LeaseID {
		case leaseNamed(1):
			if memory == nil || *memory != kept || guest != nil {
				t.Errorf("a kept peak read %+v and report %v, want %+v alone", memory, guest != nil, kept)
			}
			if used, total, ok := memory.Peak(); !ok || used != 3 || total != 8 {
				t.Errorf("its peak read %d of %d (%t)", used, total, ok)
			}
		case leaseNamed(2):
			if memory != nil || guest == nil || string(guest.Data) != "report of "+d.LeaseID {
				t.Errorf("no kept peak read %+v and report %v, want the report", memory, guest)
			}
		case leaseNamed(3):
			if memory == nil || *memory != (GuestMemory{Samples: 2}) || guest != nil {
				t.Errorf("a kept none read %+v and report %v, want no peak and no report", memory, guest != nil)
			}
			if _, _, ok := memory.Peak(); ok {
				t.Error("a kept none read as a peak")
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

// A PEAK NEVER OUTLIVES ITS REPORT: retiring a job's detail takes the peak beside the report.
func TestAGuestMemoryPeakIsRetiredWithItsReport(t *testing.T) {
	now := time.Now().UTC()
	a := retentionFleet(t, &now)

	old := detailedJob(t, a, detail{usageAt: cutoff.Add(-time.Hour), guestAt: cutoff.Add(-time.Hour), finished: true})
	recent := detailedJob(t, a, detail{usageAt: cutoff.Add(time.Hour), guestAt: cutoff.Add(time.Hour), finished: true})
	if _, err := a.RecordGuestMemories(t.Context(), []LeaseGuestMemory{
		{LeaseID: old.ID, Memory: GuestMemory{Samples: 1}}, {LeaseID: recent.ID, Memory: GuestMemory{Samples: 2}},
	}); err != nil {
		t.Fatalf("RecordGuestMemories: %v", err)
	}

	if _, err := retire(t, a, cutoff, 10); err != nil {
		t.Fatalf("RetireJobDetail: %v", err)
	}
	if got, ok := keptGuestMemory(t, a, old.ID); ok {
		t.Errorf("a retired job's peak stayed: %+v", got)
	}
	if _, ok := keptGuestMemory(t, a, recent.ID); !ok {
		t.Error("a job inside the retention lost its peak")
	}
}

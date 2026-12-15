package alloc

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// WHAT A JOB'S SERIES SAYS OF ITS RUN, KEPT SMALL BESIDE THE SERIES (#2104): the figures a reader
// judges a run's CPU by, derived by the control plane's sweep or the operator's backfill from the
// series over the window the job's history holds, so `billet jobs rightsize` reads a small row a
// run. The ledger never decodes a series: the figures arrive derived.

// JobRunWindow is what a job's series says of its run's window. Readable false is a series this
// binary could not place on the host's clock, with no figure; Inner false is no whole sample
// interval inside the window, with no inner figure.
type JobRunWindow struct {
	Readable       bool
	Span, Covered  time.Duration
	Inner          bool
	InnerSpan      time.Duration
	InnerCovered   time.Duration
	InnerCPUMicros int64
}

// Validate refuses figures the ledger's record cannot hold: a negative one, or one given where the
// row says there is none.
func (w JobRunWindow) Validate() error {
	switch {
	case !w.Readable && (w.Span != 0 || w.Covered != 0 || w.Inner):
		return fmt.Errorf("alloc: an unreadable series's run window carries figures")
	case !w.Inner && (w.InnerSpan != 0 || w.InnerCovered != 0 || w.InnerCPUMicros != 0):
		return fmt.Errorf("alloc: a run window with nothing inside it carries inner figures")
	case w.Span < 0 || w.Covered < 0 || w.InnerSpan < 0 || w.InnerCovered < 0 || w.InnerCPUMicros < 0:
		return fmt.Errorf("alloc: a run window has a negative figure")
	// THE CPU IS OVER THE INNER COVERED TIME IN MICROSECONDS, so a covered time under one would divide by zero.
	case w.InnerCovered > 0 && w.InnerCovered < time.Microsecond:
		return fmt.Errorf("alloc: a run window's inner intervals cover less than a microsecond")
	}

	return nil
}

// LeaseRunWindow is one lease's run window, for the window its history held when it was derived:
// StartedAt and ResultAt exactly as the history holds them.
type LeaseRunWindow struct {
	LeaseID             string
	StartedAt, ResultAt string
	Window              JobRunWindow
}

// The packed record a run window is written as (queries/jobrunwindows.sql RecordJobRunWindows).
const (
	packedWindowLeaseWidth = 64
	packedWindowStampWidth = 40
	packedWindowCountWidth = 19
	packedWindowRowWidth   = packedWindowLeaseWidth + 2*packedWindowStampWidth + 1 + 5*packedWindowCountWidth
)

// MaxRunWindowBatch is the most rows one write takes, one short transaction.
const MaxRunWindowBatch = 256

// maxEncodedSeries is the longest series text the sweep reads: the base64 of the largest series a node may
// send (MaxUsageSeriesBytes). One longer is damaged, and is skipped rather than read.
const maxEncodedSeries = (MaxUsageSeriesBytes + 2) / 3 * 4

// RunWindowRevision is the revision of the derivation every row this binary writes is of, and the only one it
// reads (#2104). A change to how a series is decoded or a window integrated (internal/usage's codecs and
// Timeline.RunWindowOf, rightsize.RunWindowOf) raises it, so a row an older derivation wrote is read as none
// and derived again, never read as this one's.
const RunWindowRevision = 1

// runWindowFits says a value fits a field of the record a run window is written as: printable ASCII
// with no space, at most width bytes, which every lease id and time the ledger writes is.
func runWindowFits(s string, width int) bool {
	if s == "" || len(s) > width {
		return false
	}
	for i := range len(s) {
		if c := s[i]; c <= ' ' || c > '~' {
			return false
		}
	}

	return true
}

// RunWindowFits says a run window for this lease and window fits the ledger's record.
func RunWindowFits(leaseID, startedAt, resultAt string) bool {
	return runWindowFits(leaseID, packedWindowLeaseWidth) && runWindowFits(startedAt, packedWindowStampWidth) &&
		runWindowFits(resultAt, packedWindowStampWidth)
}

// packRunWindows is rows as the statement's fixed-width records, and their count.
func packRunWindows(rows []LeaseRunWindow) (string, int64, error) {
	var b strings.Builder
	b.Grow(len(rows) * packedWindowRowWidth)

	for i := range rows {
		r := &rows[i]
		if !RunWindowFits(r.LeaseID, r.StartedAt, r.ResultAt) {
			return "", 0, fmt.Errorf("alloc: lease %q's run window does not fit the ledger's record", r.LeaseID)
		}
		if err := r.Window.Validate(); err != nil {
			return "", 0, fmt.Errorf("lease %s: %w", r.LeaseID, err)
		}

		w := &r.Window
		readable := 0
		if w.Readable {
			readable = 1
		}
		fmt.Fprintf(&b, "%-*s%-*s%-*s%d", packedWindowLeaseWidth, r.LeaseID, packedWindowStampWidth, r.StartedAt,
			packedWindowStampWidth, r.ResultAt, readable)

		// NO FIGURE IS SPACES, which the statement keeps as NULL: zeros would say the series covered none.
		count := func(ok bool, n int64) {
			if ok {
				fmt.Fprintf(&b, "%0*d", packedWindowCountWidth, n)
			} else {
				fmt.Fprintf(&b, "%*s", packedWindowCountWidth, "")
			}
		}
		count(w.Readable, int64(w.Span))
		count(w.Readable, int64(w.Covered))
		count(w.Inner, int64(w.InnerSpan))
		count(w.Inner, int64(w.InnerCovered))
		count(w.Inner, w.InnerCPUMicros)
	}

	return b.String(), int64(len(rows)), nil
}

// RecordJobRunWindows keeps a batch of run windows the sweep or the backfill derived, in one short
// transaction, each only where its series is still kept and its job's history still holds the window it
// was derived over. It answers how many it kept: a row already kept for the same window by this revision
// is left and not counted.
func (a *Allocator) RecordJobRunWindows(ctx context.Context, rows []LeaseRunWindow) (int, error) {
	// NOTHING TO KEEP TAKES NO WRITER SLOT, which a serving controller may be holding.
	if len(rows) == 0 {
		return 0, nil
	}
	if len(rows) > MaxRunWindowBatch {
		return 0, fmt.Errorf("alloc: a batch of %d run windows is over the %d a write takes", len(rows),
			MaxRunWindowBatch)
	}

	// ONE ROW A LEASE A BATCH: PostgreSQL refuses a statement whose ON CONFLICT DO UPDATE meets a row the same
	// statement inserted, where SQLite would take the first, so a batch naming a lease twice is no batch.
	seen := make(map[string]bool, len(rows))
	for i := range rows {
		if seen[rows[i].LeaseID] {
			return 0, fmt.Errorf("alloc: a batch of run windows names lease %s twice", rows[i].LeaseID)
		}
		seen[rows[i].LeaseID] = true
	}

	packed, count, err := packRunWindows(rows)
	if err != nil {
		return 0, err
	}

	var kept int64

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		kept, err = state.WriteQueries(tx).RecordJobRunWindows(ctx, ledgerdb.RecordJobRunWindowsParams{
			Packed: packed, RowCount: count, Revision: RunWindowRevision,
		})
		if err != nil {
			return fmt.Errorf("alloc: record run windows: %w", err)
		}

		return nil
	})

	return int(kept), err
}

// PendingRunWindow is a kept series whose run window is due: its job has a start and a result and no row
// for that window. StartedAt and ResultAt are as the history holds them, From and To as a reader parses
// them, zero where it cannot; Data is the series' bytes, and Unreadable says the ledger's copy of them is
// not base64 or is longer than any series a node sends, which the sweep skips rather than reads.
type PendingRunWindow struct {
	LeaseID             string
	StartedAt, ResultAt string
	From, To            time.Time
	Codec               int
	Data                []byte
	Unreadable          bool
}

// RunWindowPage is one page of the kept series: those whose run window is due, the last lease it read, where
// the next page starts (empty where there was no series after the cursor), and whether it read the last
// kept series, a page shorter than asked.
type RunWindowPage struct {
	Due  []PendingRunWindow
	Last string
	End  bool
}

// RunWindowsDue reads the next limit kept series in lease id order after after, in a read transaction of
// their own, and answers the page.
func (a *Allocator) RunWindowsDue(ctx context.Context, after string, limit int) (RunWindowPage, error) {
	var rows []ledgerdb.ListJobRunWindowPageRow

	if err := a.db.View(ctx, func(q querier) error {
		var err error
		rows, err = state.ReadQueries(q).ListJobRunWindowPage(ctx,
			ledgerdb.ListJobRunWindowPageParams{AfterLease: after, MaxRows: int64(limit),
				Revision: RunWindowRevision, MaxEncoded: maxEncodedSeries})
		if err != nil {
			return fmt.Errorf("alloc: list series whose run window is due: %w", err)
		}

		return nil
	}); err != nil {
		return RunWindowPage{}, err
	}

	// DECODED OUTSIDE THE READ, which holds a reader and, on SQLite, the snapshot a checkpoint waits for.
	page := RunWindowPage{Due: make([]PendingRunWindow, 0, len(rows)), End: len(rows) < limit}
	for _, r := range rows {
		if err := ctx.Err(); err != nil {
			return RunWindowPage{}, err
		}
		page.Last = r.LeaseID
		if r.Due != 1 {
			continue
		}
		p := PendingRunWindow{LeaseID: r.LeaseID, StartedAt: r.StartedAt, ResultAt: r.ResultAt,
			From: parseStamp(r.StartedAt), To: parseStamp(r.ResultAt), Codec: int(r.Codec)}
		data, err := base64.StdEncoding.DecodeString(r.Series)
		if err != nil || r.Oversized == 1 {
			p.Unreadable = true
		} else {
			p.Data = data
		}
		page.Due = append(page.Due, p)
	}

	return page, nil
}

// RunWindow is what the job's series said of its run, as the sweep or the backfill derived it for the
// window the job's history holds (#2104), nil where none is kept for that window: not known, never not
// measured, and its series is then for a reader to read. A row the ledger cannot read back is an error
// naming the lease.
func (d *JobDetail) RunWindow() (*JobRunWindow, error) {
	r := d.row
	if r.HasWindow != 1 {
		return nil, nil //nolint:nilnil // no window kept is a state, not an error
	}

	w := JobRunWindow{Readable: r.WindowReadable == 1}
	if r.WindowSpanNs.Valid != w.Readable || r.WindowCoveredNs.Valid != w.Readable {
		return nil, fmt.Errorf("alloc: the run window of lease %s has its coverage where it is unreadable, or "+
			"none where it is readable", r.LeaseID)
	}
	if r.WindowInnerSpanNs.Valid != r.WindowInnerCoveredNs.Valid ||
		r.WindowInnerSpanNs.Valid != r.WindowInnerCpuUs.Valid {
		return nil, fmt.Errorf("alloc: the run window of lease %s has some of its inner figures", r.LeaseID)
	}
	w.Span, w.Covered = time.Duration(r.WindowSpanNs.Int64), time.Duration(r.WindowCoveredNs.Int64)
	if r.WindowInnerSpanNs.Valid {
		w.Inner = true
		w.InnerSpan, w.InnerCovered = time.Duration(r.WindowInnerSpanNs.Int64), time.Duration(r.WindowInnerCoveredNs.Int64)
		w.InnerCPUMicros = r.WindowInnerCpuUs.Int64
	}
	if err := w.Validate(); err != nil {
		return nil, fmt.Errorf("lease %s: %w", r.LeaseID, err)
	}

	return &w, nil
}

package rightsize

import (
	"context"

	"github.com/billet-dev/billet/internal/alloc"
)

// RunWindowStore is where run windows are derived from and kept (#2104): the ledger, through the
// allocator.
type RunWindowStore interface {
	RunWindowsDue(ctx context.Context, after string, limit int) (alloc.RunWindowPage, error)
	RecordJobRunWindows(ctx context.Context, rows []alloc.LeaseRunWindow) (int, error)
}

// RunWindowTally is what a pass did: the series it read whose run window was due, how many rows it kept,
// and how many it could not derive (a series whose ledger copy is not base64, a window this binary cannot
// read, a lease or window the ledger's record cannot hold, or a figure it refuses), which keep none and
// are read as their series by a reader.
type RunWindowTally struct {
	Due, Kept, Skipped int
}

// RunWindowPage is how many kept series' keys one read of a pass lists. Each due one's bytes come with it, a
// series up to alloc.MaxUsageSeriesBytes and its base64 beside it while the page is decoded, so a page of 32
// holds at most about 40 MiB in the serving controller where 256 would hold 300.
const RunWindowPage = 32

// DeriveRunWindows derives and keeps the run windows due among the kept series after after, in lease id
// order, a page a read and a short write, for at most pages pages, or to the last series where pages is 0.
// It answers where the next pass starts, empty once it read the last series (a page shorter than asked, so a
// pass that reaches the end starts the next from the first series), and what it did. The control
// plane's sweep runs it a bounded pass at a time; `billet jobs run-windows backfill` runs it to the end. A
// series whose window is not due (its job has no result yet, or a row for its window already) costs a key's
// read and none of its bytes.
func DeriveRunWindows(ctx context.Context, store RunWindowStore, after string, pages int,
) (string, RunWindowTally, error) {
	var tally RunWindowTally

	for read := 0; pages == 0 || read < pages; read++ {
		if err := ctx.Err(); err != nil {
			return after, tally, err
		}

		page, err := store.RunWindowsDue(ctx, after, RunWindowPage)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return after, tally, err
		}
		if page.Last == "" {
			return "", tally, nil
		}
		due := page.Due
		tally.Due += len(due)

		rows := make([]alloc.LeaseRunWindow, 0, len(due))
		for i := range due {
			// A PASS STOPPED MID-PAGE IS STOPPED, at the page before it: what it derived is not kept.
			if err := ctx.Err(); err != nil {
				return after, tally, err
			}
			p := &due[i]
			if p.Unreadable || p.From.IsZero() || p.To.IsZero() || !alloc.RunWindowFits(p.LeaseID, p.StartedAt,
				p.ResultAt) {
				tally.Skipped++

				continue
			}
			// A ROW THE RECORD REFUSES IS SKIPPED, never the batch it is in: one would stop every pass at its page.
			w := RunWindowOf(p.Codec, p.Data, p.From, p.To)
			if w.Validate() != nil {
				tally.Skipped++

				continue
			}
			rows = append(rows, alloc.LeaseRunWindow{LeaseID: p.LeaseID, StartedAt: p.StartedAt,
				ResultAt: p.ResultAt, Window: w})
		}
		kept, err := store.RecordJobRunWindows(ctx, rows)
		if err != nil {
			return after, tally, err
		}
		tally.Kept += kept
		if page.End {
			return "", tally, nil
		}
		after = page.Last
	}

	return after, tally, nil
}

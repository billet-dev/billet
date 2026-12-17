package alloc

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// RetiredJobDetail is what one batch of RetireJobDetail deleted.
type RetiredJobDetail struct {
	// Jobs is how many of the jobs it was handed the batch marked retired.
	Jobs         int
	Destinations int
	GuestReports int
	Egress       int
}

// RetiredJobSeries is what one batch of RetireJobSeries deleted.
type RetiredJobSeries struct {
	// Jobs is how many of the jobs it was handed the batch marked retired.
	Jobs   int
	Series int
}

// JobsWithRetirableDetail lists at most limit finished, unretired jobs all of
// whose destinations, egress report and guest report were recorded before
// before, oldest first; a series is not among them (#519). It is a read: listing them reads every unretired job's detail,
// and that work stays outside the writer's transaction.
//
// BY recorded_at, which usage and guest reports write as RFC 3339 with its
// trailing zeros trimmed: compared as text, two times in different seconds
// order correctly, which is the resolution a retention of hours needs.
func (a *Allocator) JobsWithRetirableDetail(ctx context.Context, before time.Time, limit int) ([]string, error) {
	var out []string

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListRetirableJobDetail(ctx, ledgerdb.ListRetirableJobDetailParams{
			Before: before.UTC().Format(time.RFC3339Nano), MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list jobs whose detail is past its retention: %w", err)
		}
		out = rows

		return nil
	})

	return out, err
}

// leaseIDWidth is a lease id's length (newLeaseID: 16 random bytes in hex),
// which MarkJobDetailRetired cuts its packed list by; a change to one is a
// change to both.
const leaseIDWidth = 32

// packLeaseIDs is lease ids end to end, as MarkJobDetailRetired reads them. An
// id of any other length is refused rather than cut wrong.
func packLeaseIDs(ids []string) (string, error) {
	var b strings.Builder
	b.Grow(len(ids) * leaseIDWidth)
	for _, id := range ids {
		if len(id) != leaseIDWidth {
			return "", fmt.Errorf("alloc: lease id %q is not %d characters", id, leaseIDWidth)
		}
		b.WriteString(id)
	}

	return b.String(), nil
}

// RetireJobDetail deletes the destinations, egress report and guest report of
// the jobs leaseIDs names that are still unretired and finished, and marks each
// one's history row retired, in one transaction. A job's usage summary is
// kept, its destinations verdict cleared with its destinations, and so is its
// series, which RetireJobSeries retires past a retention of its own (#519).
func (a *Allocator) RetireJobDetail(ctx context.Context, leaseIDs []string) (RetiredJobDetail, error) {
	var out RetiredJobDetail
	if len(leaseIDs) == 0 {
		return out, nil
	}

	packed, err := packLeaseIDs(leaseIDs)
	if err != nil {
		return out, err
	}

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		stamp := ts(a.now())

		marked, err := q.MarkJobDetailRetired(ctx, ledgerdb.MarkJobDetailRetiredParams{Stamp: stamp, Packed: packed})
		if err != nil {
			return fmt.Errorf("alloc: mark %d jobs' detail retired: %w", len(leaseIDs), err)
		}
		jobs := int(marked)
		if jobs == 0 {
			return nil
		}
		destinations, err := q.DeleteRetiredJobDestinations(ctx, stamp)
		if err != nil {
			return fmt.Errorf("alloc: delete retired job destinations: %w", err)
		}
		if _, err := q.DeleteRetiredJobDestinationOpenings(ctx, stamp); err != nil {
			return fmt.Errorf("alloc: delete retired job destination openings: %w", err)
		}
		if err := q.ForgetRetiredJobDestinationTotals(ctx, stamp); err != nil {
			return fmt.Errorf("alloc: forget retired jobs' destination totals: %w", err)
		}
		guest, err := q.DeleteRetiredJobGuestReports(ctx, stamp)
		if err != nil {
			return fmt.Errorf("alloc: delete retired guest reports: %w", err)
		}
		if _, err := q.DeleteRetiredJobGuestMemory(ctx, stamp); err != nil {
			return fmt.Errorf("alloc: delete retired guest memory peaks: %w", err)
		}
		egress, err := q.DeleteRetiredJobEgress(ctx, stamp)
		if err != nil {
			return fmt.Errorf("alloc: delete retired egress reports: %w", err)
		}
		out = RetiredJobDetail{Jobs: jobs, Destinations: int(destinations), GuestReports: int(guest),
			Egress: int(egress)}

		return nil
	})

	return out, err
}

// JobsWithRetirableSeries lists at most limit finished jobs whose series is
// unretired and was recorded before before, oldest first (#519). It is a read,
// outside the writer's transaction, as JobsWithRetirableDetail is.
func (a *Allocator) JobsWithRetirableSeries(ctx context.Context, before time.Time, limit int) ([]string, error) {
	var out []string

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListRetirableJobSeries(ctx, ledgerdb.ListRetirableJobSeriesParams{
			Before: before.UTC().Format(time.RFC3339Nano), MaxRows: int64(limit),
		})
		if err != nil {
			return fmt.Errorf("alloc: list job series past their retention: %w", err)
		}
		out = rows

		return nil
	})

	return out, err
}

// RetireJobSeries deletes the series of the jobs leaseIDs names whose series is
// still unretired and that are finished, and marks each one's history row's
// series retired, in one transaction (#519).
func (a *Allocator) RetireJobSeries(ctx context.Context, leaseIDs []string) (RetiredJobSeries, error) {
	var out RetiredJobSeries
	if len(leaseIDs) == 0 {
		return out, nil
	}

	packed, err := packLeaseIDs(leaseIDs)
	if err != nil {
		return out, err
	}

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		stamp := ts(a.now())

		marked, err := q.MarkJobSeriesRetired(ctx, ledgerdb.MarkJobSeriesRetiredParams{Stamp: stamp, Packed: packed})
		if err != nil {
			return fmt.Errorf("alloc: mark %d jobs' series retired: %w", len(leaseIDs), err)
		}
		if marked == 0 {
			return nil
		}
		series, err := q.DeleteRetiredJobSeries(ctx, stamp)
		if err != nil {
			return fmt.Errorf("alloc: delete retired job series: %w", err)
		}
		// A RUN IS MEASURED ONLY WHILE ITS SERIES IS KEPT (#2104): what the series said of it goes with it.
		if _, err := q.DeleteRetiredJobRunWindows(ctx, stamp); err != nil {
			return fmt.Errorf("alloc: delete retired job run windows: %w", err)
		}
		out = RetiredJobSeries{Jobs: int(marked), Series: int(series)}

		return nil
	})

	return out, err
}

// UnnumberedUsage lists at most limit leases that finished before they could be
// numbered, oldest first. It is a read, and that work stays outside the writer's
// transaction.
func (a *Allocator) UnnumberedUsage(ctx context.Context, limit int) ([]string, error) {
	var out []string

	err := a.db.View(ctx, func(q querier) error {
		rows, err := state.ReadQueries(q).ListUnnumberedUsage(ctx, int64(limit))
		if err != nil {
			return fmt.Errorf("alloc: list leases waiting for a usage number: %w", err)
		}

		out = rows

		return nil
	})

	return out, err
}

// NumberUsage gives each of leaseIDs its place in the order `billet usage export`
// reads, in one transaction, in the order it was handed them, and answers how many
// took one. The numbers come from the counter a closing lease takes one from, so a
// reader's rule holds for these as for those: no number commits after a higher one.
func (a *Allocator) NumberUsage(ctx context.Context, leaseIDs []string) (int, error) {
	if len(leaseIDs) == 0 {
		return 0, nil
	}

	packed, err := packLeaseIDs(leaseIDs)
	if err != nil {
		return 0, err
	}

	mark, err := newUsageMark()
	if err != nil {
		return 0, err
	}

	numbered := 0

	err = a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)

		last, err := q.TakeUsageSeqs(ctx, int64(len(leaseIDs)))
		if err != nil {
			return fmt.Errorf("alloc: take usage numbers: %w", err)
		}

		rows, err := q.NumberUsage(ctx, ledgerdb.NumberUsageParams{
			Packed: packed, Base: last - int64(len(leaseIDs)), Mark: mark,
		})
		if err != nil {
			return fmt.Errorf("alloc: number %d leases' usage: %w", len(leaseIDs), err)
		}

		numbered = int(rows)

		return nil
	})

	return numbered, err
}

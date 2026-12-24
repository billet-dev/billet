package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// UsageConfirmed is the last cursor a usage export's consumer said it stored
// everything up to (#2519). The zero value is none, ever.
type UsageConfirmed struct {
	Sequence      int64
	LeaseID, Mark string
	ConfirmedAt   time.Time
}

// JobHistoryTrims is what server.job_history_retention has deleted so far. The zero
// value is nothing.
type JobHistoryTrims struct {
	Jobs            int64
	FirstAt, LastAt time.Time
	// FinishedThrough is the latest finish among the deleted jobs, and UsageThrough the
	// highest usage number.
	FinishedThrough time.Time
	UsageThrough    int64
}

// ConfirmUsage records that a consumer holds every usage record up to one, which the
// ledger is asked for again in the same transaction: a number that names another lease
// or another mark is a cursor of another history. ErrNoUsageRecord is a definite answer.
//
// THE LAST WORD STANDS, a lower number included: confirming less than before only keeps
// more.
func (db *DB) ConfirmUsage(ctx context.Context, c UsageConfirmed) error {
	if c.ConfirmedAt.IsZero() {
		return errors.New("state: confirm usage: no time")
	}

	return db.Tx(ctx, func(tx *sql.Tx) error {
		q := WriteQueries(tx)
		row, err := q.ReadUsageRecord(ctx, c.Sequence)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (row.LeaseID != c.LeaseID || row.UsageMark != c.Mark) {
			return fmt.Errorf("%w: %d", ErrNoUsageRecord, c.Sequence)
		}
		if err != nil {
			return fmt.Errorf("state: read usage record %d: %w", c.Sequence, err)
		}
		if err := q.RecordUsageConfirmed(ctx, ledgerdb.RecordUsageConfirmedParams{
			UsageSeq: c.Sequence, LeaseID: c.LeaseID, UsageMark: c.Mark,
			ConfirmedAt: c.ConfirmedAt.UTC().Format(time.RFC3339Nano),
		}); err != nil {
			return fmt.Errorf("state: confirm usage up to %d: %w", c.Sequence, err)
		}

		return nil
	})
}

// UsageConfirmed reads the last confirmation, the zero value where there is none.
func (db *DB) UsageConfirmed(ctx context.Context) (UsageConfirmed, error) {
	var out UsageConfirmed

	err := db.View(ctx, func(q Querier) error {
		var err error
		out, err = ReadUsageConfirmed(ctx, q)

		return err
	})

	return out, err
}

// ReadUsageConfirmed is UsageConfirmed inside a transaction the caller holds. A time
// that will not parse is an error, never a confirmation nobody made.
func ReadUsageConfirmed(ctx context.Context, q Querier) (UsageConfirmed, error) {
	row, err := ReadQueries(q).ReadUsageConfirmed(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return UsageConfirmed{}, nil
	}
	if err != nil {
		return UsageConfirmed{}, fmt.Errorf("state: read the confirmed usage: %w", err)
	}
	at, err := time.Parse(time.RFC3339Nano, row.ConfirmedAt)
	if err != nil {
		return UsageConfirmed{}, fmt.Errorf("state: the confirmed usage's time: %w", err)
	}

	return UsageConfirmed{Sequence: row.UsageSeq, LeaseID: row.LeaseID, Mark: row.UsageMark, ConfirmedAt: at}, nil
}

// JobHistoryTrims reads what the retention has deleted, the zero value for nothing.
func (db *DB) JobHistoryTrims(ctx context.Context) (JobHistoryTrims, error) {
	var out JobHistoryTrims

	err := db.View(ctx, func(q Querier) error {
		row, err := ReadQueries(q).ReadJobHistoryTrim(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("state: read what the job history's retention deleted: %w", err)
		}
		out = JobHistoryTrims{Jobs: row.Jobs, UsageThrough: row.UsageThrough}
		for _, t := range []struct {
			raw string
			at  *time.Time
		}{{row.FirstAt, &out.FirstAt}, {row.LastAt, &out.LastAt}, {row.FinishedThrough, &out.FinishedThrough}} {
			if *t.at, err = time.Parse(time.RFC3339Nano, t.raw); err != nil {
				return fmt.Errorf("state: when the job history was deleted: %w", err)
			}
		}

		return nil
	})

	return out, err
}

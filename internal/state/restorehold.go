package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// A RESTORE NEVER WRITES THE LEDGER IT PUTS BACK, EXCEPT TO HOLD THE DESTRUCTIVE REQUESTS IT CARRIES
// (#1465). A ledger put back from a backup may hold a removal of an owner's home that was ended since,
// in the ledger the restore replaced, while the owner's files have been written again; nothing outside
// the ledger can tell, and a control plane carrying it on would destroy them. So a restore abandons
// every open removal in the ledger it put back, in every phase, inside its exclusion and before its
// fence lifts, and reads it back: none open, or the restore fails, still fenced. It touches
// home_removals alone, and only the columns migration 153 made; a ledger older than that holds none.

// holdTimeFormat is the allocator's timestamp, nine fractional digits, so a held removal's
// finished_at sorts with every other the ledger holds.
const holdTimeFormat = "2006-01-02T15:04:05.000000000Z07:00"

// HoldDetail is what a held removal says, naming when its restore held it.
func HoldDetail(now time.Time) string {
	return "held by a ledger restore at " + now.UTC().Format(time.RFC3339) + ": this removal was open in the " +
		"backup the ledger was put back from, and may have been ended since; run `billet workspaces homes " +
		"remove` again if it is still wanted"
}

// HoldRestoredHomeRemovals abandons every open home removal in the SQLite ledger file at dbPath, a
// restore's, and answers how many it held, once a read through a fresh open finds none open. The file
// is written through a plain open that neither migrates nor turns on WAL.
func HoldRestoredHomeRemovals(ctx context.Context, dbPath string, now time.Time) (int64, error) {
	if err := requireRegularFile(dbPath); err != nil {
		return 0, err
	}

	// A RESTORED LEDGER IS IN ROLLBACK MODE until a control plane opens it; one in WAL mode is not one
	// this restore put back as it was archived, and a write would leave root's -wal and -shm beside it.
	if wal, err := walMode(dbPath); err != nil || wal {
		if err == nil {
			err = errors.New("it is in WAL mode")
		}

		return 0, fmt.Errorf("state: hold the restored ledger %s's removals: %w", dbPath, err)
	}

	db, err := sql.Open("sqlite", dsn(dbPath, "busy_timeout(2000)", "foreign_keys(ON)"))
	if err != nil {
		return 0, fmt.Errorf("state: open the restored ledger %s: %w", dbPath, err)
	}

	defer func() { _ = db.Close() }()

	db.SetMaxOpenConns(1)

	held, err := holdIn(ctx, db, func(q Querier) ([]string, error) { return userTables(ctx, q) }, now)
	if err != nil {
		return 0, fmt.Errorf("state: hold the restored ledger %s's removals: %w", dbPath, err)
	}

	// READ BACK THROUGH A FRESH OPEN, read only: what a control plane first starting finds.
	check, err := sql.Open("sqlite", dsn(dbPath, "busy_timeout(2000)", "query_only(ON)"))
	if err != nil {
		return 0, fmt.Errorf("state: reopen the restored ledger %s: %w", dbPath, err)
	}

	defer func() { _ = check.Close() }()

	if err := noneOpen(ctx, check, func(q Querier) ([]string, error) { return userTables(ctx, q) }); err != nil {
		return 0, fmt.Errorf("state: read back the restored ledger %s's held removals: %w", dbPath, err)
	}

	return held, nil
}

// HoldRestoredHomeRemovals is the hold on db, a ledger a recovery put back and opened behind its fence
// to seal: every open removal abandoned in one transaction, then a read of its own finding none open.
func (db *DB) HoldRestoredHomeRemovals(ctx context.Context, now time.Time) (int64, error) {
	var held int64

	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		n, err := WriteQueries(tx).HoldRestoredHomeRemovals(ctx, ledgerdb.HoldRestoredHomeRemovalsParams{
			Detail: HoldDetail(now), FinishedAt: now.UTC().Format(holdTimeFormat)})
		if err != nil {
			return err
		}

		if left, err := WriteQueries(tx).CountOpenHomeRemovals(ctx); err != nil || left != 0 {
			return fmt.Errorf("%d removals still open after the hold: %w", left, err)
		}

		held = n

		return nil
	}); err != nil {
		return 0, fmt.Errorf("state: hold the restored ledger's removals: %w", err)
	}

	if err := db.View(ctx, func(q Querier) error {
		left, err := ReadQueries(q).CountOpenHomeRemovals(ctx)

		switch {
		case err != nil:
			return err
		case left != 0:
			return fmt.Errorf("%d removals are still open", left)
		}

		return nil
	}); err != nil {
		return 0, fmt.Errorf("state: read back the restored ledger's held removals: %w", err)
	}

	return held, nil
}

// HoldRestoredPostgresHomeRemovals is HoldRestoredHomeRemovals for the PostgreSQL ledger dsn reaches,
// one a restore put back.
func HoldRestoredPostgresHomeRemovals(ctx context.Context, dsn DSN, now time.Time) (int64, error) {
	be := newPostgresBackend(dsn)

	pools, err := be.dataSources()
	if err != nil {
		return 0, err
	}

	db, err := sql.Open(be.driverName(), pools.writer)
	if err != nil {
		return 0, fmt.Errorf("state: open the restored PostgreSQL ledger: %w", err)
	}

	defer func() { _ = db.Close() }()

	db.SetMaxOpenConns(1)

	tables := func(q Querier) ([]string, error) { return be.userTables(ctx, q) }

	held, err := holdIn(ctx, db, tables, now)
	if err != nil {
		return 0, fmt.Errorf("state: hold the restored PostgreSQL ledger's removals: %w", err)
	}

	check, err := sql.Open(be.driverName(), pools.reader)
	if err != nil {
		return 0, fmt.Errorf("state: reopen the restored PostgreSQL ledger: %w", err)
	}

	defer func() { _ = check.Close() }()

	if err := noneOpen(ctx, check, tables); err != nil {
		return 0, fmt.Errorf("state: read back the restored PostgreSQL ledger's held removals: %w", err)
	}

	return held, nil
}

// holdIn abandons every open removal in one transaction, and reads none open in it before it commits.
// A ledger with no home_removals holds none.
func holdIn(ctx context.Context, db *sql.DB, tables func(Querier) ([]string, error), now time.Time) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}

	defer func() {
		//nolint:errcheck // after a commit there is nothing to roll back, and before one it is the failure's
		_ = tx.Rollback()
	}()

	listed, err := tables(tx)
	if err != nil {
		return 0, err
	}

	if !slices.Contains(listed, "home_removals") {
		return 0, tx.Commit()
	}

	held, err := WriteQueries(tx).HoldRestoredHomeRemovals(ctx, ledgerdb.HoldRestoredHomeRemovalsParams{
		Detail: HoldDetail(now), FinishedAt: now.UTC().Format(holdTimeFormat)})
	if err != nil {
		return 0, err
	}

	if left, err := WriteQueries(tx).CountOpenHomeRemovals(ctx); err != nil || left != 0 {
		return 0, fmt.Errorf("%d removals still open after the hold: %w", left, err)
	}

	return held, tx.Commit()
}

// noneOpen proves no removal is open, read in a transaction of its own.
func noneOpen(ctx context.Context, db *sql.DB, tables func(Querier) ([]string, error)) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}

	defer func() {
		//nolint:errcheck // after a commit there is nothing to roll back, and before one it is the failure's
		_ = tx.Rollback()
	}()

	listed, err := tables(tx)
	if err != nil {
		return err
	}

	if !slices.Contains(listed, "home_removals") {
		return nil
	}

	left, err := ReadQueries(tx).CountOpenHomeRemovals(ctx)

	switch {
	case err != nil:
		return err
	case left != 0:
		return fmt.Errorf("%d removals are still open", left)
	}

	return nil
}

package state

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// A STOP THAT LANDS ON A COMMIT IS A STOP (#2768): database/sql has rolled the transaction back by the time Commit looks,
// and its answer names no context. Without one that ended, and from anywhere but the commit, the same answer is a fault.
func TestAStopThatLandsOnACommitIsACancellation(t *testing.T) {
	t.Parallel()

	db, err := Open(t.Context(), seededDir(t))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	// rolledBack ends the transaction's context and waits until database/sql has rolled it back.
	rolledBack := func(tx *sql.Tx, cancel context.CancelFunc) error {
		cancel()

		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if _, err := tx.ExecContext(context.WithoutCancel(t.Context()), `SELECT 1`); errors.Is(err, sql.ErrTxDone) {
				return nil
			}
		}

		return errors.New("the transaction was not rolled back")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	err = db.Tx(ctx, func(tx *sql.Tx) error { return rolledBack(tx, cancel) })
	if !errors.Is(err, context.Canceled) || errors.Is(err, sql.ErrTxDone) {
		t.Errorf("Tx = %v after a stop on its commit, want the cancellation alone", err)
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error { return tx.Commit() }); !errors.Is(err, sql.ErrTxDone) ||
		errors.Is(err, context.Canceled) {
		t.Errorf("Tx = %v after its callback ended the transaction, want that said", err)
	}

	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()

	err = db.Tx(ctx, func(tx *sql.Tx) error {
		if err := rolledBack(tx, cancel); err != nil {
			return err
		}

		return sql.ErrTxDone
	})
	if !errors.Is(err, sql.ErrTxDone) || errors.Is(err, context.Canceled) {
		t.Errorf("Tx = %v after its callback used an ended transaction, want that said", err)
	}
}

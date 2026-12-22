package state

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A WRITE BEGUN BEFORE THE FENCE IS WAITED OUT: SQLite would copy the ledger beside it,
// and what it then commits would be in the ledger and not in the copy.
func TestASnapshotWaitsOutAWriteBegunBeforeTheFence(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	lock, err := LockStateDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	})

	writer, err := sql.Open("sqlite", dsnWith(LedgerPath(dir), map[string]string{"_txlock": "immediate"}))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	})

	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := WriteMaintenanceFence(dir, "test"); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(t.TempDir(), "billet.db")

	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()

	if err := lock.SnapshotLedger(short, dest); err == nil {
		t.Error("a snapshot was made beside a write that had not finished")
	}

	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused snapshot left a copy: %v", err)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	if err := lock.SnapshotLedger(ctx, dest); err != nil {
		t.Errorf("a snapshot once the write ended: %v", err)
	}
}

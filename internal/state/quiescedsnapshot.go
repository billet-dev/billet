package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// SnapshotLedger copies this directory's stopped SQLite ledger to dest, an absolute path
// nothing is at, and proves the copy whole.
//
// A METHOD OF THE LOCK, so no copy is taken by a caller that has not excluded the control
// plane. It refuses a ledger no maintenance fence closes, then waits out the write
// transactions begun before the fence, so nothing commits after the copy but a process
// that asks neither.
//
// IT IS NOT AN OPEN, which migrates: the binary asking may be the candidate, and the copy
// is what a rollback gives the release before it.
func (l *DirectoryLock) SnapshotLedger(ctx context.Context, dest string) error {
	if l == nil || l.inner == nil {
		return errors.New("state: a ledger is snapshotted only under its directory's lock")
	}

	if _, fenced, err := MaintenanceFenceReason(l.dir); err != nil {
		return err
	} else if !fenced {
		return fmt.Errorf("state: %s has no maintenance fence, so a command could write to the ledger "+
			"after its snapshot", l.dir)
	}

	if !filepath.IsAbs(dest) {
		return fmt.Errorf("state: snapshot destination %s must be an absolute path", dest)
	}

	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("state: %s already exists and billet will not write a ledger snapshot over it", dest)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("state: inspect the snapshot destination %s: %w", dest, err)
	}

	path := LedgerPath(l.dir)
	if err := requireRegularFile(path); err != nil {
		return err
	}

	if err := WriterBarrier(ctx, l.dir); err != nil {
		return err
	}

	if err := copyLedger(ctx, path, dest); err != nil {
		// WHAT A FAILED COPY LEFT IS NOT A SNAPSHOT. Nothing was at dest when this began.
		if rmErr := os.Remove(dest); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			err = errors.Join(err, rmErr)
		}

		return err
	}

	return nil
}

func copyLedger(ctx context.Context, path, dest string) error {
	source, err := sql.Open("sqlite", dsn(path, "busy_timeout(5000)", "foreign_keys(ON)"))
	if err != nil {
		return fmt.Errorf("state: open %s to snapshot it: %w", path, err)
	}

	source.SetMaxOpenConns(1)

	copyErr := sqliteBackendAt(path).snapshotInto(ctx, &DB{w: source}, dest)
	if err := errors.Join(copyErr, source.Close()); err != nil {
		return err
	}

	// ONLY ONCE THE SOURCE IS CLOSED.
	size, copied := ledgerSize(path), ledgerSize(dest)
	letGo(path, size, copied)

	if err := os.Chmod(dest, 0o600); err != nil {
		return fmt.Errorf("state: tighten the ledger snapshot %s: %w", dest, err)
	}

	if err := checkSnapshot(ctx, dest); err != nil {
		return err
	}

	if err := fsyncFile(dest); err != nil {
		return err
	}

	if err := fsyncDir(filepath.Dir(dest)); err != nil {
		return err
	}

	// ONCE IT IS ON THE DISK, since what is not is kept. Only a rollback reads it now.
	letGo(dest, copied, size)

	return nil
}

func checkSnapshot(ctx context.Context, dest string) error {
	snapshot, err := sql.Open("sqlite", dsn(dest, "busy_timeout(5000)", "query_only(ON)"))
	if err != nil {
		return fmt.Errorf("state: open the ledger snapshot %s to check it: %w", dest, err)
	}

	scan, cancel := context.WithTimeout(ctx, integrityScanBound(ledgerSize(dest)))
	defer cancel()

	if err := errors.Join(sqliteBackendAt(dest).integrityCheck(scan, snapshot, false), snapshot.Close()); err != nil {
		return fmt.Errorf("state: the ledger snapshot %s: %w", dest, err)
	}

	return nil
}

// Chown gives the lock's file to the account whose directory it is, through the
// descriptor that holds it: a lock root had to create is otherwise one the control plane
// cannot open.
func (l *DirectoryLock) Chown(uid, gid int) error {
	if err := l.inner.f.Chown(uid, gid); err != nil {
		return fmt.Errorf("state: give %s to its directory's owner: %w", DirectoryLockPath(l.dir), err)
	}

	return nil
}

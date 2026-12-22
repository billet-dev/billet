package state

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A WRITE GOES ONLY TO THE FILE THE LEDGER'S NAME LEADS TO (#2467), and the refusal says
// which way it is not: another file there, or none.
func TestAWriteToAReplacedLedgerIsRefused(t *testing.T) {
	t.Parallel()

	write := func(t *testing.T, db *DB) (ran bool, err error) {
		t.Helper()

		// A HANG GUARD: a refusal that kept its transaction leaves the one writer
		// connection out, and the next write waits for it.
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		err = db.Tx(ctx, func(*sql.Tx) error {
			ran = true

			return nil
		})

		return ran, err
	}

	for name, c := range map[string]struct {
		change func(t *testing.T, path string)
		says   string
	}{
		"another file": {func(t *testing.T, path string) {
			t.Helper()
			publishOver(t, path)
		}, "another file is at"},
		"no file": {func(t *testing.T, path string) {
			t.Helper()
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}, "nothing is at"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			db, err := Open(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })

			if ran, err := write(t, db); err != nil || !ran {
				t.Fatalf("a write before the change: ran %t, %v", ran, err)
			}

			c.change(t, LedgerPath(dir))

			for _, which := range []string{"the first write", "the next write"} {
				ran, err := write(t, db)
				if err == nil || ran {
					t.Fatalf("%s after the change: ran %t, %v", which, ran, err)
				}
				if !errors.Is(err, ErrReplaced) || !strings.Contains(err.Error(), c.says) {
					t.Fatalf("%s was refused with %v; want ErrReplaced and %q", which, err, c.says)
				}
			}
		})
	}
}

// WHAT MAY NOT REFUSE A WRITE: a state directory reached through a link, a second name for
// the ledger's own file, and that file moved away and back, all lead to the file it opened.
func TestAWriteToTheSameLedgerByAnotherRouteStands(t *testing.T) {
	t.Parallel()

	target := t.TempDir()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(target, dir); err != nil {
		t.Fatal(err)
	}
	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	write := func(when string) {
		t.Helper()
		if err := db.Tx(t.Context(), func(*sql.Tx) error { return nil }); err != nil {
			t.Fatalf("a write %s: %v", when, err)
		}
	}
	write("through a linked state directory")

	path := LedgerPath(dir)
	if err := os.Link(path, path+".link"); err != nil {
		t.Fatal(err)
	}
	write("with a second name on the ledger")

	if err := os.Rename(path, path+".aside"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".aside", path); err != nil {
		t.Fatal(err)
	}
	write("after the ledger was moved away and back")
}

// besideAController is an operator command's handle: one without the directory lock, as a
// running control plane leaves it.
func besideAController(t *testing.T, dir string, be backend) *DB {
	t.Helper()

	server, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })

	db, err := openDir(t.Context(), dir, be, openMode{admin: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if !db.unlocked {
		t.Fatal("the command's handle holds the directory lock; the test stages nothing")
	}

	return db
}

func writeNothing(t *testing.T, db *DB) error {
	t.Helper()

	return db.Tx(t.Context(), func(*sql.Tx) error { return nil })
}

// publishOver puts a copy of the ledger over its name, as a rollback does.
func publishOver(t *testing.T, path string) {
	t.Helper()

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".new", body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

// A LEDGER THAT COULD NOT BE LOOKED AT REFUSES A COMMAND'S WRITE AND NOT ITS NEXT, is
// never called replaced, and never stops a handle that holds the directory lock, which a
// control plane's is: neither publisher could have replaced that one.
func TestALedgerThatCouldNotBeReadRefusesOnlyACommandsWrite(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	be := newSQLiteBackend(dir)
	db := besideAController(t, dir, be)

	// A PATH THROUGH A FILE answers ENOTDIR, which root meets too.
	path, opened := be.path, be.opened
	be.path = filepath.Join(path, "unreadable")
	if err := writeNothing(t, db); err == nil || errors.Is(err, ErrReplaced) ||
		!strings.Contains(err.Error(), "read whether") {
		t.Fatalf("a write whose ledger could not be read: %v", err)
	}

	db.unlocked = false
	if err := writeNothing(t, db); err != nil {
		t.Fatalf("a control plane's write whose ledger could not be read: %v", err)
	}
	db.unlocked = true

	be.path, be.opened = path, nil
	if err := writeNothing(t, db); err == nil || errors.Is(err, ErrReplaced) ||
		!strings.Contains(err.Error(), "never learned which file") {
		t.Fatalf("a write through a handle that never learned its file: %v", err)
	}

	be.opened = opened
	if err := writeNothing(t, db); err != nil {
		t.Fatalf("the write after them: %v", err)
	}
}

// hookedBackend is a SQLite backend something happens around.
type hookedBackend struct {
	*sqliteBackend

	atBegin, atPrepare func()
	atCompare          func() error
	atSnapshot         func()
}

func (h *hookedBackend) snapshotInto(ctx context.Context, db *DB, path string) error {
	if h.atSnapshot != nil {
		h.atSnapshot()
	}

	return h.sqliteBackend.snapshotInto(ctx, db, path)
}

func (h *hookedBackend) beginWrite(ctx context.Context, tx *sql.Tx) error {
	if h.atBegin != nil {
		h.atBegin()
	}

	return h.sqliteBackend.beginWrite(ctx, tx)
}

func (h *hookedBackend) prepare(ctx context.Context, w *sql.DB) error {
	if h.atPrepare != nil {
		h.atPrepare()
	}

	return h.sqliteBackend.prepare(ctx, w)
}

func (h *hookedBackend) unreplaced() error {
	if h.atCompare != nil {
		return h.atCompare()
	}

	return h.sqliteBackend.unreplaced()
}

// THE FILE IS COMPARED AFTER THE TRANSACTION'S OWN FENCE CHECK. A publish that came and
// went once the transaction began is seen; and the fence is already read by the time the
// file is compared, so no publish fits between the two unseen.
func TestTheFileIsComparedAfterTheFence(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	be := &hookedBackend{sqliteBackend: newSQLiteBackend(dir)}
	db := besideAController(t, dir, be)

	be.atCompare = func() error {
		_, err := WriteMaintenanceFence(dir, "the test")

		return err
	}
	if err := writeNothing(t, db); err != nil {
		t.Fatalf("the fence was read after the file was compared: %v", err)
	}
	be.atCompare = nil
	if err := writeNothing(t, db); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("the comparison raised no fence (%v); the test stages nothing", err)
	}
	if err := os.Remove(MaintenanceFencePath(dir)); err != nil {
		t.Fatal(err)
	}

	be.atBegin = func() { publishOver(t, be.path) }
	if err := writeNothing(t, db); !errors.Is(err, ErrReplaced) {
		t.Fatalf("a write whose ledger was replaced once it began: %v", err)
	}
}

// A LEDGER REPLACED WHILE IT WAS BEING OPENED IS NOT OPENED: the connection has the file
// from before, and the handle would take the new one for its own.
func TestALedgerReplacedWhileItOpensIsRefused(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	be := &hookedBackend{sqliteBackend: newSQLiteBackend(dir)}
	be.atPrepare = func() { publishOver(t, be.path) }
	if db, err := openDir(t.Context(), dir, be, openMode{admin: true}); !errors.Is(err, ErrReplaced) {
		if err == nil {
			_ = db.Close()
		}
		t.Fatalf("a ledger replaced while it opened: %v", err)
	}
}

// A SNAPSHOT OF A REPLACED LEDGER IS NOT KEPT, or it would be the newest backup.
func TestASnapshotOfAReplacedLedgerIsNotKept(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := writeNothing(t, db); err != nil {
		t.Fatal(err)
	}
	publishOver(t, LedgerPath(dir))

	to := filepath.Join(t.TempDir(), "snapshot.db")
	if err := db.SnapshotInto(t.Context(), to); !errors.Is(err, ErrReplaced) {
		t.Fatalf("a snapshot of a replaced ledger: %v", err)
	}
	if _, err := os.Lstat(to); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the snapshot was kept (%v)", err)
	}
}

// NOR IS ONE MADE ONCE AN UPGRADE BEGAN, which may hold a candidate's ledger.
func TestASnapshotOverAnUpgradeIsNotKept(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	be := &hookedBackend{sqliteBackend: newSQLiteBackend(dir)}
	db := besideAController(t, dir, be)
	be.atSnapshot = func() {
		if _, err := WriteMaintenanceFence(dir, "the test"); err != nil {
			t.Errorf("raise the fence: %v", err)
		}
	}

	to := filepath.Join(t.TempDir(), "snapshot.db")
	if err := db.SnapshotInto(t.Context(), to); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("a snapshot made across the fence: %v", err)
	}
	if _, err := os.Lstat(to); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the snapshot was kept (%v)", err)
	}
}

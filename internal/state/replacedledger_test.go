package state

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A WRITE GOES ONLY TO THE FILE THE LEDGER'S NAME LEADS TO (#2467), and the refusal says
// which way it is not: another file there, none there, or a handle that never learned.
func TestAWriteToAReplacedLedgerIsRefused(t *testing.T) {
	t.Parallel()

	write := func(db *DB) (ran bool, err error) {
		err = db.Tx(t.Context(), func(*sql.Tx) error {
			ran = true

			return nil
		})

		return ran, err
	}

	for name, c := range map[string]struct {
		change   func(t *testing.T, db *DB, path string)
		replaced bool
		says     string
	}{
		"another file": {func(t *testing.T, _ *DB, path string) {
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
		}, true, "put another file at"},
		"no file": {func(t *testing.T, _ *DB, path string) {
			t.Helper()
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}, true, "nothing is at"},
		"never learned": {func(t *testing.T, db *DB, _ string) {
			t.Helper()
			be, ok := db.backend.(*sqliteBackend)
			if !ok {
				t.Fatalf("the backend is a %T", db.backend)
			}
			be.opened = nil
		}, false, "never learned which file"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			db, err := Open(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })

			if ran, err := write(db); err != nil || !ran {
				t.Fatalf("a write before the change: ran %t, %v", ran, err)
			}

			c.change(t, db, LedgerPath(dir))

			ran, err := write(db)
			if err == nil || ran {
				t.Fatalf("a write after the change: ran %t, %v", ran, err)
			}
			if errors.Is(err, ErrReplaced) != c.replaced || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("refused with %v; want ErrReplaced %t and %q", err, c.replaced, c.says)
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

// A LEDGER THAT COULD NOT BE LOOKED AT REFUSES THAT WRITE AND NOT THE NEXT, and is never
// called replaced: could not tell is not no.
func TestALedgerThatCouldNotBeReadRefusesOnlyThatWrite(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	db, err := Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	be, ok := db.backend.(*sqliteBackend)
	if !ok {
		t.Fatalf("the backend is a %T", db.backend)
	}
	write := func() error { return db.Tx(t.Context(), func(*sql.Tx) error { return nil }) }
	if err := write(); err != nil {
		t.Fatal(err)
	}

	// A PATH THROUGH A FILE answers ENOTDIR, which root meets too.
	path := be.path
	be.path = filepath.Join(path, "unreadable")
	if err := write(); err == nil || errors.Is(err, ErrReplaced) || !strings.Contains(err.Error(), "read whether") {
		t.Fatalf("a write whose ledger could not be read: %v", err)
	}
	be.path = path
	if err := write(); err != nil {
		t.Fatalf("the write after it: %v", err)
	}
}

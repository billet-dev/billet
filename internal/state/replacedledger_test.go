package state

import (
	"database/sql"
	"errors"
	"os"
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

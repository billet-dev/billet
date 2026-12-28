package server

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

func onPostgres() bool { return os.Getenv("BILLET_TEST_LEDGER") == "postgres" }

// openState opens a throwaway control-plane database for one test.
//
// SQLITE UNLESS ASKED OTHERWISE, as internal/alloc's suite is: BILLET_TEST_LEDGER=postgres
// opens a PostgreSQL ledger of the test's own, and without a server the test fails.
func openState(t *testing.T) *state.DB {
	t.Helper()

	var (
		db  *state.DB
		err error
	)

	if onPostgres() {
		dsn := os.Getenv("BILLET_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Fatal("BILLET_TEST_LEDGER asks for PostgreSQL and BILLET_TEST_POSTGRES_DSN is unset")
		}

		db, err = state.OpenPostgres(t.Context(), t.TempDir(), ledgertest.PostgresDSN(t, dsn))
	} else {
		db, err = state.Open(t.Context(), ledgertest.Dir(t))
	}

	if err != nil {
		t.Fatalf("open the test ledger: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	return db
}

// TestMain drops the PostgreSQL template ledger this binary migrated, when a run
// against PostgreSQL built one, so a run leaves no database behind it (#1241).
func TestMain(m *testing.M) {
	code := m.Run()

	if err := ledgertest.DropPostgresTemplate(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)

		if code == 0 {
			code = 1
		}
	}

	os.Exit(code)
}

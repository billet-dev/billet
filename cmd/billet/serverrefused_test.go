package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/ops/host"
	"github.com/billet-dev/billet/internal/state"
)

// THE STATUS SAYS ONE THING: the ledger refuses this release. A fault beside the refusal,
// and every other end, keeps the ordinary one, since a rollback acts on it (#2621).
func TestTheServerSaysWhenItsLedgerRefusesItsRelease(t *testing.T) {
	env := cli.Env{Stdout: io.Discard, Stderr: io.Discard}

	for name, c := range map[string]struct {
		err  error
		want int
	}{
		"served by a newer release":   {fmt.Errorf("open: %w: v0.94.0", state.ErrReleaseBehind), host.ExitLedgerRefuses},
		"migrated by a newer release": {fmt.Errorf("open: %w: 191", state.ErrSchemaAhead), host.ExitLedgerRefuses},
		"and its close failed":        {errors.Join(state.ErrReleaseBehind, errors.New("the lock is stuck")), 1},
		"another failure":             {errors.New("the port is taken"), 1},
		"a successor's fence":         {state.ErrLeadershipLost, 1},
	} {
		err := serverEnded(t.Context(), env, name == "a successor's fence", c.err)
		if got := cli.ExitStatus(err); got != c.want || !errors.Is(err, c.err) || err.Error() != c.err.Error() {
			t.Errorf("%s: ended %d with %q, want %d with %q", name, got, err, c.want, c.err)
		}
	}
}

// AND A REAL SERVER'S REFUSAL REACHES IT WHOLE, through the open and its cleanup.
func TestAServerOverANewerLedgerEndsWithTheRefusalsStatus(t *testing.T) {
	cfg := stopTestConfig(t)

	db, err := state.Open(t.Context(), cfg.Server.IdentityDir)
	if err != nil {
		t.Fatal(err)
	}

	err = db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO schema_migrations (version, name, checksum, applied_at)
			VALUES (9999, 'from-the-future', 'x', '2026-12-29T00:00:00Z')`)

		return err
	})
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}

	ended := stopTestRun(t, t.Context(), cfg, stopHooks{})
	if got := cli.ExitStatus(ended.exit); got != host.ExitLedgerRefuses {
		t.Errorf("it ended %d, want %d: %v", got, host.ExitLedgerRefuses, ended.exit)
	}
}

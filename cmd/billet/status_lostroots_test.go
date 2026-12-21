package main

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// STATUS COUNTS THE ROOT DISKS LOST HOSTS LEFT (#2336), and says nothing of none.
func TestStatusCountsTheRootDisksLostHostsLeft(t *testing.T) {
	stateDir := t.TempDir()
	ledgertest.Seed(t, stateDir)
	path := writeCAConfig(t, stateDir)

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })

	status := func() string {
		return capture(t, func() {
			if err := cmdStatus(t.Context(), processEnv(), []string{"--config", path}); err != nil {
				t.Error(err)
			}
		})
	}

	if out := status(); strings.Contains(out, "lost hosts left") {
		t.Errorf("with none left status says:\n%s", out)
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO workspace_computes
			(id, kind, node, provider, store_id, vcpu, memory, phase, gone_proof, created_at)
			VALUES ('c1', 'browser_session', 'n', 'firecracker', 's', 1, 1, 'gone', 'operator_forced', 't')`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if out := status(); !strings.Contains(out, "1 root disk(s) lost hosts left in their stores: 1 waiting their turn") {
		t.Errorf("with one left status says:\n%s", out)
	}
}

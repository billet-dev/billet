package host

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// CHECK WARNS OF A FINISHED JOB STILL HELD, not of one whose destroy is still on its way; it says whether
// anything is still asking, and a result time it cannot read is said rather than taken for a recent one.
func TestCheckWarnsOfAFinishedJobStillHeld(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 22, 7, 0, 0, 0, time.UTC)

	var out bytes.Buffer
	writeFinishedLeases(&out, []alloc.FinishedLease{
		{ID: "stranded", Tier: "t1", Node: "n1", Phase: alloc.PhaseCustody, Result: "succeeded",
			ResultAt: "2026-12-22T06:49:00Z"},
		{ID: "asked", Tier: "t2", Node: "n2", Phase: alloc.PhaseBusy, Result: "failed",
			ResultAt: "2026-12-22T06:39:27Z", Owed: true},
		{ID: "on-its-way", Tier: "t1", Node: "n1", Phase: alloc.PhaseTeardown, Result: "succeeded",
			ResultAt: "2026-12-22T06:51:00Z"},
		{ID: "proving", Tier: "t2", Node: "n2", Phase: alloc.PhaseTeardown, Result: "failed",
			ResultAt: "2026-12-22T06:39:27Z", Owed: true},
		{ID: "hold-just-ended", Tier: "t1", Node: "n1", Phase: alloc.PhaseBusy, Result: "failed",
			ResultAt: "2026-12-22T05:50:00Z", KeptUntil: "2026-12-22T06:51:00Z"},
		{ID: "unreadable", Tier: "t1", Node: "n1", Phase: alloc.PhaseCustody, Result: "failed", ResultAt: "no time"},
	}, now)

	for _, want := range []string{
		"WARN lease stranded (t1) on node n1 is still held in custody, and GitHub reported its job succeeded " +
			"11m0s ago; nothing is asking its node to end it",
		"WARN lease asked (t2) on node n2 is still held in busy, and GitHub reported its job failed 20m33s ago; " +
			"the control plane keeps asking",
		"WARN lease proving (t2) on node n2 is still held in teardown, and GitHub reported its job failed 20m33s " +
			"ago; the control plane is waiting for its node to prove the compute gone",
		"its job failed at a time this ledger cannot tell",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the check does not say %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "on-its-way") || strings.Contains(out.String(), "hold-just-ended") {
		t.Errorf("the check warns of a job that finished nine minutes ago:\n%s", out.String())
	}
}

// A LEDGER THAT COULD NOT BE READ IS SAID, never taken for one with nothing to say.
func TestCheckSaysItCouldNotReadFinishedLeases(t *testing.T) {
	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 1, MaxMemory: config.GiB}, nil)
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	unread, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	reportFinishedLeases(unread, cli.Env{Stdout: &out}, a)
	if !strings.Contains(out.String(), "could not read whether a finished job still holds its lease") {
		t.Errorf("an unread ledger was said as %q", out.String())
	}
}

// billet check ITSELF SAYS THEM, of the ledger its configuration names.
func TestCheckReportsTheFinishedLeasesOfItsLedger(t *testing.T) {
	t.Setenv("BILLET_MAINTENANCE", "1")

	cfgPath := checkConfigFixture(t)
	db, err := state.Open(t.Context(), filepath.Join(filepath.Dir(cfgPath), "server"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO leases
			(id, tier, vcpu, memory, phase, epoch, created_at, heartbeat_at, expires_at)
			VALUES ('stranded', 't1', 1, 1, 'custody', 1, '2026-12-22T06:00:00Z', '2026-12-22T06:00:00Z',
				'2999-01-01T00:00:00Z')`); err != nil {
			return err
		}

		_, err := tx.ExecContext(t.Context(), `INSERT INTO job_history
			(lease_id, tier, vcpu, memory, queued_at, result, result_at)
			VALUES ('stranded', 't1', 1, 1, '2026-12-22T06:00:00Z', 'succeeded', '2020-01-01T00:00:00Z')`)

		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	out := capture(t, func() {
		if _, err := runCheck(t.Context(), processEnv(), checkOptions{configPath: cfgPath}); err != nil {
			t.Errorf("runCheck: %v", err)
		}
	})
	if !strings.Contains(out, "WARN lease stranded (t1)") {
		t.Errorf("check did not say its ledger's finished lease:\n%s", out)
	}
}

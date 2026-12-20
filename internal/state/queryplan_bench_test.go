package state

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/state/ledgerdb"
)

// longLedgerClosed is how many closed leases the benchmark's ledger holds: a lease is
// never deleted, so a deployment's table grows by every job it ever ran.
const longLedgerClosed = 100_000

// longLedger is a ledger of longLedgerClosed closed leases and a few dozen open ones
// across several tiers, as a long-running deployment's is.
func longLedger(b *testing.B) *DB {
	b.Helper()

	db, err := Open(b.Context(), b.TempDir())
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	b.Cleanup(func() { _ = db.Close() })

	now := time.Now().UTC()
	at := now.Format(time.RFC3339Nano)
	later := now.Add(time.Hour).Format(time.RFC3339Nano)

	err = db.Tx(b.Context(), func(tx *sql.Tx) error {
		w := WriteQueries(tx)
		for i := range longLedgerClosed + 60 {
			phase := "done"
			if i%7 == 0 {
				phase = "failed"
			}

			if i >= longLedgerClosed {
				phase = []string{"capacity", "launching", "online", "busy", "custody", "quarantine"}[i%6]
			}

			if err := w.InsertLease(b.Context(), ledgerdb.InsertLeaseParams{
				ID: fmt.Sprintf("lease-%07d", i), Tier: fmt.Sprintf("tier-%d", i%12),
				TargetNode: sql.NullString{String: "node-1", Valid: true}, GuestOs: "linux",
				Providers: "docker", Phase: phase, Vcpu: 2, Memory: 1 << 30, RequestedVcpu: 2,
				RequestedMemory: 1 << 30, CreatedAt: at, HeartbeatAt: at, ExpiresAt: later,
			}); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		b.Fatalf("seed the ledger: %v", err)
	}

	return db
}

// THE READS A LISTENER MAKES ON EVERY PASS, AND THE HEARTBEAT'S, ON A LONG LEDGER
// (#1772): each reads the open leases alone, through the partial indexes, so its
// time is the open leases', not every lease's. On the reference plane on 2026-12-09
// the first of them took 2.3 s on a 1.27 GB ledger while it scanned every lease.
func BenchmarkTheOpenLeaseReadsOnALongLedger(b *testing.B) {
	db := longLedger(b)
	ctx := b.Context()

	for name, read := range map[string]func(ReadOps) error{
		"ListServiceableRunnerLeaseIDs": func(q ReadOps) error {
			_, err := q.ListServiceableRunnerLeaseIDs(ctx, "tier-3")

			return err
		},
		"CountActiveRunnersAt": func(q ReadOps) error {
			_, err := q.CountActiveRunnersAt(ctx, ledgerdb.CountActiveRunnersAtParams{Tier: "tier-3", ScaleSetID: 7, Target: "billet-dev"})

			return err
		},
		"CountActiveRunnerLeases": func(q ReadOps) error {
			_, err := q.CountActiveRunnerLeases(ctx, "tier-3")

			return err
		},
		"CountKeptCover": func(q ReadOps) error {
			_, err := q.CountKeptCover(ctx, ledgerdb.CountKeptCoverParams{Tier: "tier-3", ScaleSetID: 7, Target: "billet-dev"})

			return err
		},
		"ListExpiredLeases": func(q ReadOps) error {
			_, err := q.ListExpiredLeases(ctx, ledgerdb.ListExpiredLeasesParams{
				Cutoff: time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339Nano), MaxRows: 100,
			})

			return err
		},
		"ListOpenLeasesForHold": func(q ReadOps) error {
			_, err := q.ListOpenLeasesForHold(ctx, 1000)

			return err
		},
	} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				if err := db.View(ctx, func(q Querier) error { return read(ReadQueries(q)) }); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

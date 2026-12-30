package state

import (
	"database/sql"
	"slices"
	"testing"
)

// MIGRATION 171 FORGETS A RESERVATION ALREADY HANDED TO A NODE AND NEVER READ (#516): nothing held it
// to the process its start was handed to, which may have created the checkout at another size. One
// never handed to a node is kept, as is every size read.
func TestMigration171ForgetsADispatchedUnreadReservation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dir := t.TempDir()

	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// AT 170, JUST BEFORE THE MIGRATION UNDER TEST, which the open below applies again: rewindNewest
	// takes back 191, and this 190, 189, 188, 187, 186, 185, 184, 183, 182, 181, 180, 179, 178, 177, 176, 175, 174, 173, 172 and 171.
	rewindNewest(t, db)

	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		for _, stmt := range slices.Concat(undoLeaseRunnerEnd, undoRunnerGoldenHosts, undoJobHistoryRetention, undoHomeKeySettledBy, undoGoldenPasskeys, undoKeepAliveRefusals, undoIdleMissed, undoJobGitHubStartedAt, undoWorkspaceRootDiscards, undoLeaseProvedCustodyHash, undoGoldenRootReservations, undoLeaseScaleSet, undoGoldenFamilyOwed, undoKeptAssignmentEnds, undoGoldenStoreListings, undoHomeRemovalGuard, undoLeaseLaunch, undoIdleStop, undoGoldenDiskBytes, undoWorkspaceReservationsUnchecked) {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("rewind to version 170: %v", err)
	}

	const gib = int64(1) << 30

	rows := []struct {
		id               string
		read, reserved   int64
		dispatched       bool
		wantRead, wantRe int64
	}{
		{"dispatched-unread", 0, 32 * gib, true, 0, 0},
		{"undispatched", 0, 32 * gib, false, 0, 32 * gib},
		{"dispatched-read", 40 * gib, 32 * gib, true, 40 * gib, 32 * gib},
		{"dispatched-nothing-reserved", 0, 0, true, 0, 0},
	}

	if err := db.Tx(ctx, func(tx *sql.Tx) error {
		for _, r := range rows {
			if _, err := tx.ExecContext(ctx, `INSERT INTO workspaces (id, owner, organisation, repository, name, `+
				`golden_id, volume, state, created_at, updated_at, volume_bytes, reserved_volume_bytes) VALUES (?, `+
				`'octocat', 'acme', 'acme/web', ?, 'g', 'v', 'creating', '2026-12-18T00:00:00Z', `+
				`'2026-12-18T00:00:00Z', ?, ?)`, r.id, r.id, r.read, r.reserved); err != nil {
				return err
			}

			if r.dispatched {
				if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_dispatches (workspace_id, first_at) `+
					`VALUES (?, '2026-12-18T00:00:00Z')`, r.id); err != nil {
					return err
				}
			}
		}

		return nil
	}); err != nil {
		t.Fatalf("seed at 170: %v", err)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db, err = Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open at 171: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	for _, r := range rows {
		var read, reserved int64

		if err := db.View(ctx, func(q Querier) error {
			return q.QueryRowContext(ctx, `SELECT volume_bytes, reserved_volume_bytes FROM workspaces WHERE id = ?`,
				r.id).Scan(&read, &reserved)
		}); err != nil {
			t.Fatalf("read %s: %v", r.id, err)
		}

		if read != r.wantRead || reserved != r.wantRe {
			t.Errorf("%s: read %d, reserved %d after migration 171; want %d and %d", r.id, read, reserved,
				r.wantRead, r.wantRe)
		}
	}
}

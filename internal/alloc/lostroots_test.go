package alloc

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/workspace"
)

// lostWorkspace is a running workspace whose host was lost, decommissioned and its compute asserted gone.
func lostWorkspace(t *testing.T) (*Allocator, workspace.Workspace, workspace.Compute) {
	t.Helper()

	a, epoch := newWorkspaceAllocator(t)
	ws, c := runningWorkspace(t, a, publishedGolden(t, a, epoch), "lost")
	decommission(t, a, wsHost)

	if err := a.MarkComputeGone(t.Context(), c.ID, c.Epoch, workspace.ProofOperatorForced, "ops"); err != nil {
		t.Fatalf("MarkComputeGone: %v", err)
	}

	return a, ws, c
}

// setRows runs statements against the ledger, for a state a clause is judged by alone.
func setRows(t *testing.T, a *Allocator, stmts ...string) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		for _, s := range stmts {
			if _, err := tx.ExecContext(t.Context(), s); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// lostRootOf is compute's row among the owed, and whether it is there.
func lostRootOf(t *testing.T, a *Allocator, compute string) (LostRoot, bool) {
	t.Helper()

	roots, err := a.LostRoots(t.Context())
	if err != nil {
		t.Fatalf("LostRoots: %v", err)
	}

	for i := range roots {
		if roots[i].Compute == compute {
			return roots[i], true
		}
	}

	return LostRoot{}, false
}

// A ROOT IS OWED ONLY FOR A COMPUTE AN OPERATOR ASSERTED GONE (#2336): one its own host proved stopped or absent is
// that host's to discard, one in a store acknowledged lost has nobody to ask, and one with no store recorded
// names none.
func TestARootIsOwedOnlyForAComputeAssertedGone(t *testing.T) {
	a, ws, c := lostWorkspace(t)

	r, ok := lostRootOf(t, a, c.ID)
	if !ok || r.Held || r.Store != wsStore || r.Node != wsHost || r.Workspace != ws.ID || r.Kind != workspace.KindWorkspace {
		t.Fatalf("the asserted compute's root is %+v (%t), want it owed in %s and not held", r, ok, wsStore)
	}

	for name, stmt := range map[string]string{
		"its host proved it stopped":  `UPDATE workspace_computes SET gone_proof = 'teardown_stopped' WHERE id = '` + c.ID + `'`,
		"its host proved it absent":   `UPDATE workspace_computes SET gone_proof = 'inventory_absent' WHERE id = '` + c.ID + `'`,
		"it is not gone":              `UPDATE workspace_computes SET phase = 'running' WHERE id = '` + c.ID + `'`,
		"it names no store":           `UPDATE workspace_computes SET store_id = '' WHERE id = '` + c.ID + `'`,
		"its store is recorded lost ": `INSERT INTO lost_workspace_stores (id, store_id, reason, acknowledged_by, acknowledged_at) VALUES ('l1', '` + wsStore + `', 'burned', 'ops', '2026-12-21T00:00:00Z')`,
	} {
		t.Run(name, func(t *testing.T) {
			a, _, c2 := lostWorkspace(t)
			// THE SAME STATEMENT ON THIS LEDGER'S OWN COMPUTE.
			setRows(t, a, strings.ReplaceAll(stmt, c.ID, c2.ID))

			if r, ok := lostRootOf(t, a, c2.ID); ok {
				t.Errorf("its root is owed: %+v", r)
			}
		})
	}
}

// WHAT HOLDS A WORKSPACE'S ROOT, EACH CLAUSE ALONE (#2336): a generation it may carry, by any of the three ways it
// may carry one, until the generation is finished with; and only a proof releases it.
func TestALostRootIsHeldWhileAGenerationItCarriesMayBeWanted(t *testing.T) {
	// gen inserts a generation of the lost workspace in state, sourced from and claimed by the computes given.
	const other = "ffffffffffffffffffffffffffffffff"

	type fixture struct{ ws, c string }

	gen := func(f fixture, state, source, claimed string) string {
		return `INSERT INTO workspace_generations (id, workspace_id, source_compute, node, store_id, state, claimed_by, created_at)
			VALUES ('eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee', '` + f.ws + `', '` + source + `', 'n', 's', '` + state + `', '` + claimed + `', '2026-01-01T00:00:00Z')`
	}
	later := func(f fixture, phase string) string {
		return `INSERT INTO workspace_computes (id, kind, workspace_id, node, provider, store_id, vcpu, memory, phase, created_at)
			VALUES ('` + other + `', 'workspace', '` + f.ws + `', 'n2', 'firecracker', 's', 1, 1, '` + phase + `', '9999-01-01T00:00:00Z')`
	}
	ws := func(f fixture, set string) string {
		return `UPDATE workspaces SET ` + set + ` WHERE id = '` + f.ws + `'`
	}

	for _, tc := range []struct {
		name       string
		rows       func(fixture) []string
		held       bool
		recovering bool
	}{
		{name: "no generation, nobody has recovered it", rows: func(fixture) []string { return nil }},
		{name: "eligible, nobody has recovered it", held: true,
			rows: func(f fixture) []string { return []string{gen(f, "eligible", f.c, "")} }},
		{name: "cut short by the loss, nobody has recovered it", held: true,
			rows: func(f fixture) []string { return []string{gen(f, "invalid", f.c, "")} }},
		{name: "claimed by it", held: true,
			rows: func(f fixture) []string { return []string{gen(f, "claimed", other, f.c)} }},
		{name: "the one it resumed", held: true, rows: func(f fixture) []string {
			return []string{gen(f, "eligible", other, ""),
				`UPDATE workspace_computes SET generation_id = 'eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee' WHERE id = '` + f.c + `'`}
		}},
		{name: "another compute's", rows: func(f fixture) []string { return []string{gen(f, "eligible", other, "")} }},
		{name: "consumed", rows: func(f fixture) []string { return []string{gen(f, "consumed", f.c, "")} }},
		{name: "eligible, its workspace destroying",
			rows: func(f fixture) []string { return []string{gen(f, "eligible", f.c, ""), ws(f, "state = 'destroying'")} }},
		{name: "claimed, its workspace destroyed",
			rows: func(f fixture) []string { return []string{gen(f, "claimed", f.c, ""), ws(f, "state = 'destroyed'")} }},
		{name: "eligible, its workspace failed",
			rows: func(f fixture) []string { return []string{gen(f, "eligible", f.c, ""), ws(f, "state = 'failed'")} }},
		{name: "invalid, a later compute only placed", held: true,
			rows: func(f fixture) []string { return []string{gen(f, "invalid", f.c, ""), later(f, "placed")} }},
		{name: "invalid, a later compute launching", held: true,
			rows: func(f fixture) []string { return []string{gen(f, "invalid", f.c, ""), later(f, "launching")} }},
		{name: "invalid, a later compute refused", held: true,
			rows: func(f fixture) []string { return []string{gen(f, "invalid", f.c, ""), later(f, "refused")} }},
		{name: "invalid, a later compute gone, never recorded running", held: true,
			rows: func(f fixture) []string { return []string{gen(f, "invalid", f.c, ""), later(f, "gone")} }},
		{name: "invalid, a later compute running",
			rows: func(f fixture) []string { return []string{gen(f, "invalid", f.c, ""), later(f, "running")} }},
		{name: "invalid, a later compute gone after a suspension of it", rows: func(f fixture) []string {
			return []string{gen(f, "invalid", f.c, ""), later(f, "gone"),
				`INSERT INTO workspace_generations (id, workspace_id, source_compute, node, state, created_at)
				 VALUES ('dddddddddddddddddddddddddddddddd', '` + f.ws + `', '` + other + `', 'n2', 'eligible', '9999-01-01T00:00:00Z')`}
		}},
		{name: "eligible, a later compute running", held: true,
			rows: func(f fixture) []string { return []string{gen(f, "eligible", f.c, ""), later(f, "running")} }},
		{name: "eligible, its recovery asked", held: true, recovering: true, rows: func(f fixture) []string {
			return []string{gen(f, "eligible", f.c, ""), ws(f, "state = 'needs_recovery', request = 'recover'")}
		}},
		{name: "eligible, its recovery asked, a VMM of it still charged", held: true, rows: func(f fixture) []string {
			return []string{gen(f, "eligible", f.c, ""), later(f, "stopping"),
				ws(f, "state = 'needs_recovery', request = 'recover'")}
		}},
		{name: "eligible, its workspace's row missing", held: true, rows: func(f fixture) []string {
			return []string{gen(f, "eligible", f.c, ""), `DELETE FROM workspaces WHERE id = '` + f.ws + `'`}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, w, c := lostWorkspace(t)
			setRows(t, a, tc.rows(fixture{ws: w.ID, c: c.ID})...)

			r, ok := lostRootOf(t, a, c.ID)
			if !ok || r.Held != tc.held || r.Recovering != tc.recovering {
				t.Errorf("its root is %+v (%t), want held %t and recovering %t", r, ok, tc.held, tc.recovering)
			}
		})
	}
}

// A BUILDER'S ROOT IS HELD UNTIL ITS GOLDEN IS PAST ITS BUILD AND PUBLICATION, and one whose golden cannot be found
// stays held; a browser session's carries nothing (#2336).
func TestALostBuildersRootIsHeldWhileItsGoldenMayBeCaptured(t *testing.T) {
	for state, held := range map[string]bool{"building": true, "publishing": true, "published": false, "retired": false,
		"removing": false, "removed": false, "failed": false, "": true} {
		t.Run("golden "+state, func(t *testing.T) {
			a, ws, c := lostWorkspace(t)
			golden := `UPDATE goldens SET state = '` + state + `' WHERE id = '` + ws.GoldenID + `'`

			if state == "" {
				golden = `SELECT 1`
				ws.GoldenID = "no-such-golden"
			}

			setRows(t, a, golden, `UPDATE workspace_computes SET kind = 'golden_build', workspace_id = '', golden_id = '`+
				ws.GoldenID+`' WHERE id = '`+c.ID+`'`)

			if r, ok := lostRootOf(t, a, c.ID); !ok || r.Held != held {
				t.Errorf("its root is %+v (%t), want held %t", r, ok, held)
			}
		})
	}

	a, _, c := lostWorkspace(t)
	setRows(t, a, `UPDATE workspace_computes SET kind = 'browser_session', workspace_id = '' WHERE id = '`+c.ID+`'`)

	if r, ok := lostRootOf(t, a, c.ID); !ok || r.Held {
		t.Errorf("a browser session's root is %+v (%t), want it owed", r, ok)
	}
}

// WHAT BECAME OF A LOST ROOT IS KEPT, AND ITS PROOF ONCE (#2336): one refused is asked again after the others, with
// why; one proved gone is owed no more, whatever is noted after; and a compute its own host proved gone has none.
func TestALostRootsDiscardIsRecordedOnce(t *testing.T) {
	ctx := t.Context()
	a, _, c := lostWorkspace(t)

	if err := a.NoteLostRoot(ctx, c.ID, "host-b", "it is open by client.7"); err != nil {
		t.Fatal(err)
	}

	if r, ok := lostRootOf(t, a, c.ID); !ok || r.Detail != "it is open by client.7" || r.AskedAt == "" {
		t.Fatalf("after a refusal its root is %+v (%t), want it owed and saying why", r, ok)
	}

	for range 2 {
		if err := a.FinishLostRoot(ctx, c.ID, "host-b"); err != nil {
			t.Fatalf("FinishLostRoot: %v", err)
		}
	}

	if err := a.NoteLostRoot(ctx, c.ID, "host-c", "late"); err != nil {
		t.Fatal(err)
	}

	if r, ok := lostRootOf(t, a, c.ID); ok {
		t.Errorf("a root proved gone is owed again: %+v", r)
	}

	b, _, d := lostWorkspace(t)
	setRows(t, b, `UPDATE workspace_computes SET gone_proof = 'teardown_stopped' WHERE id = '`+d.ID+`'`)

	if err := b.FinishLostRoot(ctx, d.ID, "host-b"); !errors.Is(err, ErrWorkspaceRefused) {
		t.Errorf("a proof about a root its own host discards = %v, want ErrWorkspaceRefused", err)
	}
}

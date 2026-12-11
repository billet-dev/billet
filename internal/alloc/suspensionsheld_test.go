package alloc

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// suspending is wsHost's registration as a node that suspends, which each case below changes.
func suspending() NodeRegistration {
	reg := testRegistration(wsHost, config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	reg.RunsWorkspaces, reg.BuildsGoldens, reg.GoldenStore = true, true, wsStore
	reg.SuspendsWorkspaces = true

	return reg
}

// A NODE THAT WITHDRAWS SUSPENDING IS REFUSED WHILE IT HOLDS A GENERATION THAT MAY STILL BE
// WRITTEN OR RESUMED THERE, AND ONLY THEN (#514): one writing, complete, eligible or claimed
// refuses it, naming its workspace; one consumed or invalid does not; and the node registering
// as it did is registered.
func TestANodeThatStopsSuspendingIsRefusedWhileItHoldsAGeneration(t *testing.T) {
	t.Parallel()

	for state, refused := range map[string]bool{
		"writing": true, "complete": true, "eligible": true, "claimed": true,
		"consumed": false, "invalid": false,
	} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()

			a, epoch := newWorkspaceAllocator(t)
			g := publishedGolden(t, a, epoch)
			ws, _ := runningWorkspace(t, a, g, "held")

			generation(t, a, ws.ID, wsHost, state)

			quiet := suspending()
			quiet.SuspendsWorkspaces = false

			_, err := a.RegisterNode(t.Context(), quiet)

			switch {
			case refused && (!errors.Is(err, ErrSuspensionsHeld) || !strings.Contains(err.Error(), ws.ID)):
				t.Fatalf("a node holding a %s generation stopped suspending = %v, want ErrSuspensionsHeld naming %s",
					state, err, ws.ID)
			case !refused && err != nil:
				t.Fatalf("a node holding only a %s generation stopped suspending = %v, want it registered", state, err)
			}

			if _, err := a.RegisterNode(t.Context(), suspending()); err != nil {
				t.Errorf("the node saying it suspends again = %v", err)
			}
		})
	}
}

// EVERY WITHDRAWAL IS ONE, AND A NODE NOT YET READY IS NOT (#514): a wire below the one that
// seals a generation refuses even a node saying it suspends, and so does a new backend, site or
// store; a node that runs no workspace yet, or whose store cannot say what it is now, registers,
// and is recorded suspending nothing, so nothing is placed on it until it says it does.
func TestEveryWithdrawalOfSuspendingIsRefusedAndReadinessIsNone(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change  func(*NodeRegistration)
		refused bool
	}{
		"below the wire that seals one": {func(r *NodeRegistration) {
			r.WireMax, r.WireVersion = SuspendsWireVersion-1, SuspendsWireVersion-1
		}, true},
		"on another site":  {func(r *NodeRegistration) { r.Site = "elsewhere" }, true},
		"on another store": {func(r *NodeRegistration) { r.GoldenStore = "another-store" }, true},
		"another backend":  {func(r *NodeRegistration) { r.Provider = config.ProviderDocker }, true},
		// SAYING IT RUNS WORKSPACES AND NOT THAT IT SUSPENDS, PLACED NONE FOR A HOME IT DOES NOT
		// SERVE: a withdrawal all the same, judged by what it said.
		"placed none, saying it runs and not that it suspends": {func(r *NodeRegistration) {
			r.RunsWorkspaces, r.SaidRunsWorkspaces, r.SuspendsWorkspaces = false, true, false
		}, true},
		// SAYING IT SUSPENDS, WHICH IT DOES NOT YET: recorded suspending nothing all the same.
		"not yet ready": {func(r *NodeRegistration) {
			r.RunsWorkspaces, r.SuspendsWorkspaces = false, true
		}, false},
		"its store unsaid": {func(r *NodeRegistration) {
			r.RunsWorkspaces, r.SuspendsWorkspaces, r.GoldenStore = false, false, ""
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			a, epoch := newWorkspaceAllocator(t)
			g := publishedGolden(t, a, epoch)
			ws, _ := runningWorkspace(t, a, g, "held")

			// NO LEASE AND NO COMPUTE HOLDS IT, so the backend's and the site's own guards, which
			// count those, let a move through, and only the generation refuses it.
			endComputesOf(t, a, ws.ID)
			generation(t, a, ws.ID, wsHost, "eligible")

			reg := suspending()
			tc.change(&reg)

			_, err := a.RegisterNode(t.Context(), reg)

			switch {
			case tc.refused && (!errors.Is(err, ErrSuspensionsHeld) || !strings.Contains(err.Error(), ws.ID)):
				t.Fatalf("a node %s = %v, want ErrSuspensionsHeld naming %s", name, err, ws.ID)
			case !tc.refused && err != nil:
				t.Fatalf("a node %s = %v, want it registered", name, err)
			case !tc.refused && suspendsRecorded(t, a, wsHost):
				t.Fatalf("a node %s is recorded suspending", name)
			}
		})
	}
}

// A DESTROYED, FAILED OR DESTROYING WORKSPACE'S GENERATIONS, AND ANOTHER NODE'S, ARE NOT THIS
// ONE'S TO KEEP (#514): a destroying workspace's discard is sent only at the wire that removes
// its generations, so it holds back no node.
func TestOnlyALiveWorkspacesGenerationOnThisNodeHoldsIt(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := runningWorkspace(t, a, g, "elsewhere")

	generation(t, a, ws.ID, "another-host", "eligible")

	for _, state := range []string{"destroyed", "failed", "destroying"} {
		gone, _ := runningWorkspace(t, a, g, state)
		generation(t, a, gone.ID, wsHost, "claimed")

		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET state = $1 WHERE id = $2`, state, gone.ID)

			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	quiet := suspending()
	quiet.SuspendsWorkspaces = false

	if _, err := a.RegisterNode(t.Context(), quiet); err != nil {
		t.Errorf("a node holding only another node's and ended workspaces' generations = %v", err)
	}
}

// generation records a generation of workspace on node in state, in wsStore, as the ledger's
// own row.
func generation(t *testing.T, a *Allocator, workspace, node, state string) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO workspace_generations
			(id, workspace_id, source_compute, node, store_id, state, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)`, "gen-"+workspace+"-"+state, workspace, "source", node, wsStore,
			state, "2026-12-06T00:00:00Z")

		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// endComputesOf closes every compute of workspace, as a proof of each one's end does.
func endComputesOf(t *testing.T, a *Allocator, workspace string) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspace_computes SET phase = 'gone' WHERE workspace_id = $1`,
			workspace)

		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// suspendsRecorded is whether the ledger records node as one that suspends.
func suspendsRecorded(t *testing.T, a *Allocator, node string) bool {
	t.Helper()

	var suspends int64

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT suspends_workspaces FROM nodes WHERE name = $1`,
			node).Scan(&suspends)
	}); err != nil {
		t.Fatal(err)
	}

	return suspends != 0
}

// A STORE THAT COULD NOT SAY WHAT IT IS IS NO MOVE, AND A MOVE AFTER IT IS JUDGED BY EACH
// GENERATION'S OWN STORE (#514): the node is recorded with none, so nothing of its store is asked
// of it, and another store said later strands what was written in the first, whatever the node
// was recorded with in between.
func TestAStoreUnsaidIsNoMoveAndAMoveAfterItIsJudged(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := runningWorkspace(t, a, g, "held")

	endComputesOf(t, a, ws.ID)
	generation(t, a, ws.ID, wsHost, "eligible")

	unsaid := suspending()
	unsaid.RunsWorkspaces, unsaid.SuspendsWorkspaces, unsaid.GoldenStore = false, false, ""

	if _, err := a.RegisterNode(t.Context(), unsaid); err != nil {
		t.Fatalf("a node whose store could not say what it is = %v, want it registered", err)
	}

	if recorded := goldenStoreOf(t, a, wsHost); recorded != "" {
		t.Errorf("a node whose store could not say what it is is recorded on store %q, want none", recorded)
	}

	moved := suspending()
	moved.GoldenStore = "another-store"

	if _, err := a.RegisterNode(t.Context(), moved); !errors.Is(err, ErrSuspensionsHeld) ||
		!strings.Contains(err.Error(), ws.ID) {
		t.Fatalf("a move to another store after one unsaid = %v, want ErrSuspensionsHeld naming %s", err, ws.ID)
	}

	if _, err := a.RegisterNode(t.Context(), suspending()); err != nil {
		t.Errorf("the node back on its store = %v", err)
	}
}

// A NODE THAT MOVES HOLDS BACK A DESTROYING WORKSPACE'S GENERATIONS, WHATEVER THEIR STATE (#514):
// its destroy sends each to that node and its store, which a moved node refuses. One that only
// stops saying it suspends does not, its discard sent at the wire that removes them.
func TestAMoveHoldsBackADestroyingWorkspacesGenerations(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := runningWorkspace(t, a, g, "destroying")

	endComputesOf(t, a, ws.ID)
	generation(t, a, ws.ID, wsHost, "invalid")

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET state = 'destroying' WHERE id = $1`, ws.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	quiet := suspending()
	quiet.SuspendsWorkspaces = false

	if _, err := a.RegisterNode(t.Context(), quiet); err != nil {
		t.Errorf("a node that stops suspending, holding a destroying workspace's generation = %v", err)
	}

	// NOR ONE BELOW THE WIRE WHOSE STORE COULD NOT SAY WHAT IT IS, which is no move.
	older := suspending()
	older.WireMax, older.WireVersion, older.GoldenStore = SuspendsWireVersion-1, SuspendsWireVersion-1, ""
	older.RunsWorkspaces, older.SuspendsWorkspaces = false, false

	if _, err := a.RegisterNode(t.Context(), older); err != nil {
		t.Errorf("a node below the wire, its store unsaid, holding a destroying workspace's generation = %v", err)
	}

	moved := suspending()
	moved.Site = "elsewhere"

	if _, err := a.RegisterNode(t.Context(), moved); !errors.Is(err, ErrSuspensionsHeld) ||
		!strings.Contains(err.Error(), ws.ID) {
		t.Errorf("a node that moves, holding a destroying workspace's generation = %v, want ErrSuspensionsHeld", err)
	}
}

// goldenStoreOf is the store the ledger records node on.
func goldenStoreOf(t *testing.T, a *Allocator, node string) string {
	t.Helper()

	var store string

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT golden_store FROM nodes WHERE name = $1`, node).Scan(&store)
	}); err != nil {
		t.Fatal(err)
	}

	return store
}

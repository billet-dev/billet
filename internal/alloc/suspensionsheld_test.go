package alloc

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// A NODE THAT STOPS SAYING IT SUSPENDS IS REFUSED WHILE IT HOLDS A GENERATION THAT MAY STILL BE
// WRITTEN, RESUMED OR DISCARDED THERE, AND ONLY THEN (#514): one writing, complete, eligible or
// claimed refuses it, naming its workspace; one consumed or invalid, one on another node, or one
// of a workspace destroyed does not; and the node saying it suspends again is registered.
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

			quiet := testRegistration(wsHost, config.ProviderFirecracker)
			quiet.VCPU, quiet.Memory = 8, 16*config.GiB
			quiet.WireMax, quiet.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
			quiet.RunsWorkspaces, quiet.BuildsGoldens, quiet.GoldenStore = true, true, wsStore

			_, err := a.RegisterNode(t.Context(), quiet)

			switch {
			case refused && (!errors.Is(err, ErrSuspensionsHeld) || !strings.Contains(err.Error(), ws.ID)):
				t.Fatalf("a node holding a %s generation stopped suspending = %v, want ErrSuspensionsHeld naming %s",
					state, err, ws.ID)
			case !refused && err != nil:
				t.Fatalf("a node holding only a %s generation stopped suspending = %v, want it registered", state, err)
			}

			again := quiet
			again.SuspendsWorkspaces = true

			if _, err := a.RegisterNode(t.Context(), again); err != nil {
				t.Errorf("the node saying it suspends again = %v", err)
			}
		})
	}

	// ANOTHER NODE'S GENERATION, AND A DESTROYED WORKSPACE'S, ARE NOT THIS ONE'S TO KEEP.
	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	ws, _ := runningWorkspace(t, a, g, "elsewhere")

	generation(t, a, ws.ID, "another-host", "eligible")

	gone, _ := runningWorkspace(t, a, g, "gone")
	generation(t, a, gone.ID, wsHost, "complete")

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE workspaces SET state = 'destroyed' WHERE id = ?`, gone.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	quiet := testRegistration(wsHost, config.ProviderFirecracker)
	quiet.VCPU, quiet.Memory = 8, 16*config.GiB
	quiet.WireMax, quiet.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	quiet.RunsWorkspaces, quiet.BuildsGoldens, quiet.GoldenStore = true, true, wsStore

	if _, err := a.RegisterNode(t.Context(), quiet); err != nil {
		t.Errorf("a node holding only another node's and a destroyed workspace's generations = %v", err)
	}
}

// generation records a generation of workspace on node in state, as the ledger's own row.
func generation(t *testing.T, a *Allocator, workspace, node, state string) {
	t.Helper()

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO workspace_generations
			(id, workspace_id, source_compute, node, state, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`, "gen-"+workspace+"-"+state, workspace, "source", node, state,
			"2026-12-06T00:00:00Z")

		return err
	}); err != nil {
		t.Fatal(err)
	}
}

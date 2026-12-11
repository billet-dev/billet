package app

import (
	"context"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// atHoldersWire registers the scripted host again at the wire a suspend ending its holders is
// placed at, as its process says it speaks.
func atHoldersWire(t *testing.T, a *alloc.Allocator, wire *scriptedWire) {
	t.Helper()

	epoch, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: ctlNode, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
		WireMin: nodeapi.MinVersion, WireMax: alloc.SuspendHoldersWireVersion,
		WireVersion: alloc.SuspendHoldersWireVersion, RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: ctlStore,
		SuspendsWorkspaces: true,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	wire.mu.Lock()
	wire.epoch = epoch
	wire.mu.Unlock()
}

// holder is a guest's holders, the first at pid: all eight named, and three more counted.
func holder(pid int) *nodeapi.WorkspaceHolders {
	h := &nodeapi.WorkspaceHolders{More: 3}
	for i := range workspace.MaxHolders {
		h.Named = append(h.Named, nodeapi.WorkspaceHolder{PID: pid + i, User: "runner", Command: "vim", Path: "/home/x"})
	}

	return h
}

// A SUSPEND CARRIES ITS OWNER'S ASKING TO END THE HOLDERS OF ITS HOME TO ITS NODE, AND RECORDS WHAT
// ITS GUEST NAMED (#514 (d)): the command ends them only when its request asked; one refused for its
// holders records them on the workspace; those its guest ended are recorded on its generation,
// whether the suspend was then undone or carried out; and anything past the guest's bounds is
// recorded as none.
func TestASuspendCarriesItsHoldersBetweenItsRequestAndItsNode(t *testing.T) {
	t.Parallel()

	tooMany := &nodeapi.WorkspaceHolders{Named: make([]nodeapi.WorkspaceHolder, workspace.MaxHolders+1)}

	for name, tc := range map[string]struct {
		end         bool
		aborts      bool
		held, ended *nodeapi.WorkspaceHolders
		want        workspace.State
		wantHeld    int
		wantEnded   int
	}{
		"refused for its holders": {aborts: true, held: holder(41), want: workspace.StateRunning, wantHeld: 41},
		"ended them and undone": {end: true, aborts: true, ended: holder(42), want: workspace.StateRunning,
			wantEnded: 42},
		"ended them and suspended": {end: true, ended: holder(42), want: workspace.StateSuspended, wantEnded: 42},
		"holders past the guest's bounds": {aborts: true, held: tooMany, ended: tooMany,
			want: workspace.StateRunning},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctl, a, wire := controllerOver(t)
			ws := runningWorkspace(t, ctl, a)

			sealable(t, a)
			atHoldersWire(t, a, wire)

			wire.mu.Lock()
			wire.suspendAborts, wire.suspendHolders, wire.endedHolders = tc.aborts, tc.held, tc.ended
			wire.mu.Unlock()

			if err := ctl.Suspend(t.Context(), ws.ID, "octocat", tc.end); err != nil {
				t.Fatalf("request a suspend: %v", err)
			}

			// EVERY PASS RUN FIRST: a workspace reads running before its suspend is begun.
			passes(t, ctl, 4)

			got := settleTo(t, ctl, ws.ID, a, tc.want)
			if got.State != tc.want {
				t.Fatalf("the workspace is %s, want %s", got.State, tc.want)
			}

			if sent := lastStart(t, wire, nodeapi.CommandWorkspaceSuspend); sent.EndHolders != tc.end {
				t.Errorf("the suspend was sent ending its holders %t, want %t", sent.EndHolders, tc.end)
			}

			heldPID := 0
			if got.SuspendHolders != nil {
				heldPID = got.SuspendHolders.Named[0].PID

				if got.SuspendHolders.Count() != workspace.MaxHolders+3 {
					t.Errorf("recorded %d holders, want all eight named and three more", got.SuspendHolders.Count())
				}
			}

			gens, err := a.Generations(t.Context(), ws.ID)
			if err != nil || len(gens) != 1 {
				t.Fatalf("the workspace has %d generations (%v), want one", len(gens), err)
			}

			endedPID := 0
			if gens[0].Ended != nil {
				endedPID = gens[0].Ended.Named[0].PID

				if gens[0].Ended.Count() != workspace.MaxHolders+3 {
					t.Errorf("recorded %d ended, want all eight named and three more", gens[0].Ended.Count())
				}
			}

			if heldPID != tc.wantHeld || endedPID != tc.wantEnded {
				t.Errorf("recorded holders %d and ended %d, want %d and %d", heldPID, endedPID, tc.wantHeld,
					tc.wantEnded)
			}

			// THE WORKSPACE SHOWS WHAT ITS LAST SUSPENSION ENDED, AS ITS GENERATION RECORDS IT.
			shownPID := 0
			if got.SuspendEnded != nil {
				shownPID = got.SuspendEnded.Named[0].PID
			}

			if shownPID != tc.wantEnded {
				t.Errorf("the workspace shows its last suspension ended %d, want %d", shownPID, tc.wantEnded)
			}
		})
	}
}

// A SUSPEND ENDING ITS HOLDERS IS SENT ONLY TO A PROCESS AT THE WIRE THAT CARRIES IT (#514 (d)): one
// begun in the pass that finds its process below it was never asked, and is undone, the workspace
// running on; one begun earlier waits, since an earlier ask may have reached the node.
func TestASuspendEndingItsHoldersIsSentOnlyAtItsWire(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		keyErr error
		later  int
		want   workspace.State
	}{
		"below the wire when begun": {want: workspace.StateRunning},
		"below the wire once begun": {keyErr: context.DeadlineExceeded, later: nodeapi.VersionSuspendHolders - 1,
			want: workspace.StateSuspending},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			keys := &steeredGenerationKeys{suspendErr: tc.keyErr}
			ctl, a, wire, _, _ := controllerOnLedger(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
				workspacectl.WithGenerationKeys(keys))
			ws := runningWorkspace(t, ctl, a)

			sealable(t, a)
			atHoldersWire(t, a, wire)

			if err := ctl.Suspend(t.Context(), ws.ID, "octocat", true); err != nil {
				t.Fatalf("request a suspend: %v", err)
			}

			if tc.later == 0 {
				wire.mu.Lock()
				wire.wires = map[string]int{ctlNode: nodeapi.VersionSuspendHolders - 1}
				wire.mu.Unlock()
			}

			passes(t, ctl, 4)

			if tc.later != 0 {
				keys.mu.Lock()
				keys.suspendErr = nil
				keys.mu.Unlock()

				wire.mu.Lock()
				wire.wires = map[string]int{ctlNode: tc.later}
				wire.mu.Unlock()

				passes(t, ctl, 2)
			}

			got := settleTo(t, ctl, ws.ID, a, tc.want)
			if got.State != tc.want {
				t.Fatalf("the workspace is %s, want %s", got.State, tc.want)
			}

			if slices.Contains(wire.kinds(), nodeapi.CommandWorkspaceSuspend) {
				t.Errorf("a suspend ending its holders was sent to a process below its wire (asked %v)", wire.kinds())
			}

			// BEGUN, NOT REFUSED BEFORE: its one generation is undone only where the workspace runs on.
			gens, err := a.Generations(t.Context(), ws.ID)
			if err != nil || len(gens) != 1 {
				t.Fatalf("the workspace has %d generations (%v), want the suspend's one", len(gens), err)
			}

			if invalid := gens[0].State == workspace.GenerationInvalid; invalid != (tc.want == workspace.StateRunning) {
				t.Errorf("the suspend's generation is %s, want invalid only for an undone suspend", gens[0].State)
			}
		})
	}
}

// THE EDGE ASKS THE LEDGER THE SUSPEND ITS OWNER ASKED (#514 (d)): ending the holders of its home when it said so.
func TestTheEdgeAsksASuspendEndingItsHolders(t *testing.T) {
	t.Parallel()

	ctl, a, wire := controllerOver(t)
	ws := runningWorkspace(t, ctl, a)

	sealable(t, a)
	atHoldersWire(t, a, wire)

	edge := edgeOver(t, a, grantedAccess{})
	if err := edge.Suspend(t.Context(), ws.ID, "octocat", true); err != nil {
		t.Fatalf("a suspend ending its holders through the edge: %v", err)
	}

	if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.Request != workspace.RequestSuspend ||
		!got.RequestEndHolders {
		t.Errorf("the ledger records %q, ending its holders %t (%v)", got.Request, got.RequestEndHolders, err)
	}
}

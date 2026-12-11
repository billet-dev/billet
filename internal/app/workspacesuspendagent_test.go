package app

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// atAgentWire registers the scripted host again at wire, as its process says it speaks.
func atAgentWire(t *testing.T, a *alloc.Allocator, wire *scriptedWire, version int) {
	t.Helper()

	epoch, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: ctlNode, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
		WireMin: nodeapi.MinVersion, WireMax: version, WireVersion: version, RunsWorkspaces: true,
		BuildsGoldens: true, GoldenStore: ctlStore, SuspendsWorkspaces: true,
	})
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	wire.mu.Lock()
	wire.epoch = epoch

	if wire.wires == nil {
		wire.wires = map[string]int{}
	}

	wire.wires[ctlNode] = version
	wire.mu.Unlock()
}

// A SUSPENSION ITS GUEST REFUSED BECAUSE THE CODING AGENT DID NOT END IN TIME IS ASKED AGAIN ONCE, A
// LITTLE LATER (#1682): not before its thirty seconds, the same way and by whom it was asked, and
// never a second time; one refused for anything else, one a process below the wire refused, and one
// overtaken by anything asked of its workspace since are asked nothing again, and a later suspension
// its owner asked is the one a later refusal retries.
func TestASuspensionRefusedForItsAgentIsAskedAgainOnce(t *testing.T) {
	t.Parallel()

	type world struct {
		ctl   *workspacectl.Controller
		a     *alloc.Allocator
		wire  *scriptedWire
		ws    workspace.Workspace
		clock *testClock
	}

	for name, tc := range map[string]struct {
		why       string
		wire      int
		between   func(t *testing.T, w world)
		silent    bool
		agentEnds bool
		wantAsked int
		wantBy    string
		wantEnd   bool
		want      workspace.State
	}{
		"its agent ends by the retry": {why: nodeapi.AbortedForAgent, agentEnds: true, wantAsked: 2,
			wantBy: "operator", wantEnd: true, want: workspace.StateSuspended},
		"its agent never ends": {why: nodeapi.AbortedForAgent, wantAsked: 2, wantBy: "operator", wantEnd: true,
			want: workspace.StateRunning},
		"its retry answered only later": {why: nodeapi.AbortedForAgent, silent: true, wantAsked: 2,
			wantBy: "operator", wantEnd: true, want: workspace.StateRunning},
		"refused for another reason": {wantAsked: 1, want: workspace.StateRunning},
		"refused by a process below the wire": {why: nodeapi.AbortedForAgent,
			wire: nodeapi.VersionSuspendAgentBusy - 1, wantAsked: 1, want: workspace.StateRunning},
		"its owner's later suspension refused for its holders": {why: nodeapi.AbortedForAgent,
			between: func(t *testing.T, w world) {
				t.Helper()

				w.wire.mu.Lock()
				w.wire.suspendAbortedFor = ""
				w.wire.mu.Unlock()

				if err := w.ctl.Suspend(t.Context(), w.ws.ID, "octocat", false); err != nil {
					t.Fatalf("its owner's suspend: %v", err)
				}

				passes(t, w.ctl, 2)
			}, wantAsked: 2, want: workspace.StateRunning},
		"its owner's later suspension refused for its agent": {why: nodeapi.AbortedForAgent,
			between: func(t *testing.T, w world) {
				t.Helper()

				// ITS THIRTY SECONDS ARE COUNTED FROM ITS OWN REFUSAL, never the earlier one's.
				w.clock.advance(20 * time.Second)

				if err := w.ctl.Suspend(t.Context(), w.ws.ID, "octocat", false); err != nil {
					t.Fatalf("its owner's suspend: %v", err)
				}

				passes(t, w.ctl, 2)
			}, wantAsked: 3, wantBy: "octocat", wantEnd: false, want: workspace.StateRunning},
		"its owner's use of it": {why: nodeapi.AbortedForAgent,
			between: func(t *testing.T, w world) {
				t.Helper()

				if err := w.a.RecordWorkspaceActivity(t.Context(), w.ws.ID, time.Now().Add(time.Hour)); err != nil {
					t.Fatalf("its owner's use: %v", err)
				}
			}, wantAsked: 1, want: workspace.StateRunning},
		"its owner's removal refused": {why: nodeapi.AbortedForAgent,
			between: func(t *testing.T, w world) {
				t.Helper()

				w.wire.mu.Lock()
				w.wire.removal = &nodeapi.WorkspaceResult{CheckoutUnsaved: true}
				w.wire.mu.Unlock()

				if err := w.a.RequestRemoval(t.Context(), w.ws.ID, "octocat", true); err != nil {
					t.Fatalf("its owner's removal: %v", err)
				}

				passes(t, w.ctl, 2)
			}, wantAsked: 1, want: workspace.StateRunning},
		"its owner's removal": {why: nodeapi.AbortedForAgent,
			between: func(t *testing.T, w world) {
				t.Helper()

				if err := w.ctl.Remove(t.Context(), w.ws.ID, "octocat", false); err != nil {
					t.Fatalf("remove the workspace: %v", err)
				}
			}, wantAsked: 1, want: workspace.StateDestroyed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clock := newTestClock()
			ctl, a, wire := controllerOver(t, workspacectl.WithClock(clock.now))
			ws := runningWorkspace(t, ctl, a)

			sealable(t, a)
			atAgentWire(t, a, wire, max(tc.wire, nodeapi.VersionSuspendAgentBusy))

			if tc.wire != 0 {
				atAgentWire(t, a, wire, tc.wire)
			}

			wire.mu.Lock()
			wire.suspendAborts, wire.suspendAbortedFor = true, tc.why
			wire.mu.Unlock()

			if err := ctl.Suspend(t.Context(), ws.ID, "operator", true); err != nil {
				t.Fatalf("request a suspend: %v", err)
			}

			passes(t, ctl, 4)

			if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateRunning ||
				got.Request != workspace.RequestNone {
				t.Fatalf("after its refusal the workspace is %s asking %q (%v), want running asking nothing",
					got.State, got.Request, err)
			}

			if tc.between != nil {
				tc.between(t, world{ctl: ctl, a: a, wire: wire, ws: ws, clock: clock})
			}

			asked := wire.count(nodeapi.CommandWorkspaceSuspend)

			wire.mu.Lock()
			wire.suspendAborts = !tc.agentEnds
			wire.mu.Unlock()

			// NOT BEFORE ITS THIRTY SECONDS.
			clock.advance(29 * time.Second)
			passes(t, ctl, 2)

			if got := wire.count(nodeapi.CommandWorkspaceSuspend); got != asked {
				t.Fatalf("the host was asked %d suspends before the retry was due, want %d", got, asked)
			}

			// ASKED THE WAY, AND BY WHOM, ITS REQUEST WAS: recorded by the pass it falls due in.
			clock.advance(2 * time.Second)
			passes(t, ctl, 1)

			if tc.wantBy != "" {
				got, err := a.Workspace(t.Context(), ws.ID)
				if err != nil || got.Request != workspace.RequestSuspend || got.RequestedBy != tc.wantBy ||
					got.RequestEndHolders != tc.wantEnd {
					t.Fatalf("the retry recorded %q by %q ending holders %t (%v), want a suspend by %q ending them %t",
						got.Request, got.RequestedBy, got.RequestEndHolders, err, tc.wantBy, tc.wantEnd)
				}
			}

			// A RETRY ITS HOST DOES NOT ANSWER FOR A WHILE IS STILL THE RETRY when it is refused.
			if tc.silent {
				wire.mu.Lock()
				wire.offline = map[string]bool{ctlNode: true}
				wire.mu.Unlock()

				passes(t, ctl, 3)

				wire.mu.Lock()
				wire.offline = nil
				wire.mu.Unlock()
			}

			passes(t, ctl, 4)

			// AND THE RETRY'S OWN REFUSAL IS NEVER ASKED AGAIN, HOWEVER LONG IT WAITS.
			clock.advance(5 * time.Minute)
			passes(t, ctl, 4)

			if got := wire.count(nodeapi.CommandWorkspaceSuspend); got != tc.wantAsked {
				t.Errorf("the host was asked %d suspends, want %d", got, tc.wantAsked)
			}

			got := settleTo(t, ctl, ws.ID, a, tc.want)
			if got.State != tc.want || (tc.want == workspace.StateRunning && got.Request != workspace.RequestNone) {
				t.Errorf("the workspace is %s asking %q, want %s", got.State, got.Request, tc.want)
			}
		})
	}
}

package app

import (
	"testing"
	"time"

	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// suspendsAsked is how many suspends the scripted host was asked.
func suspendsAsked(wire *scriptedWire) int {
	wire.mu.Lock()
	defer wire.mu.Unlock()

	n := 0

	for i := range wire.asked {
		if wire.asked[i].Kind == nodeapi.CommandWorkspaceSuspend {
			n++
		}
	}

	return n
}

// A SUSPENSION ITS GUEST REFUSED BECAUSE THE CODING AGENT DID NOT END IN TIME IS ASKED AGAIN ONCE, A
// LITTLE LATER (#1682): not before its wait, the same way its owner asked it, and never a second
// time; one refused for anything else, or overtaken by another request, is asked nothing again.
func TestASuspensionRefusedForItsAgentIsAskedAgainOnce(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		why       string
		agentEnds bool
		overtaken bool
		wantAsked int
		want      workspace.State
	}{
		"its agent ends by the retry":    {why: nodeapi.AbortedForAgent, agentEnds: true, wantAsked: 2, want: workspace.StateSuspended},
		"its agent never ends":           {why: nodeapi.AbortedForAgent, wantAsked: 2, want: workspace.StateRunning},
		"refused for another reason":     {wantAsked: 1, want: workspace.StateRunning},
		"overtaken by its owner's other": {why: nodeapi.AbortedForAgent, overtaken: true, wantAsked: 1, want: workspace.StateDestroyed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clock := newTestClock()
			ctl, a, wire := controllerOver(t, workspacectl.WithClock(clock.now))
			ws := runningWorkspace(t, ctl, a)

			sealable(t, a)
			atHoldersWire(t, a, wire)

			wire.mu.Lock()
			wire.suspendAborts, wire.suspendAbortedFor = true, tc.why
			wire.mu.Unlock()

			if err := ctl.Suspend(t.Context(), ws.ID, "octocat", true); err != nil {
				t.Fatalf("request a suspend: %v", err)
			}

			passes(t, ctl, 4)

			// REFUSED, AND NOT ASKED AGAIN BEFORE ITS WAIT.
			if got := suspendsAsked(wire); got != 1 {
				t.Fatalf("the host was asked %d suspends before the wait, want 1", got)
			}

			if got, err := a.Workspace(t.Context(), ws.ID); err != nil || got.State != workspace.StateRunning ||
				got.Request != workspace.RequestNone {
				t.Fatalf("after its refusal the workspace is %s asking %q (%v), want running asking nothing",
					got.State, got.Request, err)
			}

			if tc.overtaken {
				if err := ctl.Remove(t.Context(), ws.ID, "octocat", false); err != nil {
					t.Fatalf("remove the workspace: %v", err)
				}
			}

			wire.mu.Lock()
			wire.suspendAborts = !tc.agentEnds
			wire.mu.Unlock()

			clock.advance(31 * time.Second)
			passes(t, ctl, 4)

			// AND THE RETRY'S OWN REFUSAL IS NEVER ASKED AGAIN, HOWEVER LONG IT WAITS.
			clock.advance(5 * time.Minute)
			passes(t, ctl, 4)

			if got := suspendsAsked(wire); got != tc.wantAsked {
				t.Errorf("the host was asked %d suspends, want %d", got, tc.wantAsked)
			}

			if tc.wantAsked == 2 {
				if sent := lastStart(t, wire, nodeapi.CommandWorkspaceSuspend); !sent.EndHolders {
					t.Errorf("the retry was sent not ending its holders, as its owner asked")
				}
			}

			got := settleTo(t, ctl, ws.ID, a, tc.want)
			if got.State != tc.want || (tc.want == workspace.StateRunning && got.Request != workspace.RequestNone) {
				t.Errorf("the workspace is %s asking %q, want %s", got.State, got.Request, tc.want)
			}
		})
	}
}

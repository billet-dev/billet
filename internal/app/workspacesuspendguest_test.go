package app

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// A SUSPENSION ITS NODE REFUSED BECAUSE THE GUEST'S HOLD WAS NOT YET LISTENING IS ASKED AGAIN, BACKING
// OFF, UNTIL ITS BOUND (#2186): a guest whose hold comes up is suspended by a later ask; one whose hold
// never does is asked more than once, then refused for good once ten minutes have passed since its first
// refusal, and asked nothing more however long it waits; a process below the wire that names the reason
// is asked nothing again, as before.
func TestASuspensionRefusedForAGuestNotReadyIsAskedAgainUntilItsBound(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		wire        int
		readyAt     int // the ask from which the hold answers; 0 is never
		wantState   workspace.State
		wantAsked   int // exactly, when not zero
		wantRetried bool
	}{
		"the hold answers on the third ask": {readyAt: 3, wantState: workspace.StateSuspended, wantAsked: 3},
		"the hold never answers":            {wantState: workspace.StateRunning, wantRetried: true},
		"refused by a process below the wire": {wire: nodeapi.VersionSuspendGuestNotReady - 1,
			wantState: workspace.StateRunning, wantAsked: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clock := newTestClock()
			ctl, a, wire := controllerOver(t, workspacectl.WithClock(clock.now))
			ws := runningWorkspace(t, ctl, a)

			sealable(t, a)

			version := nodeapi.Version
			if tc.wire != 0 {
				version = tc.wire
			}

			atAgentWire(t, a, wire, version)

			wire.mu.Lock()
			wire.suspendAborts, wire.suspendAbortedFor = true, nodeapi.AbortedForGuest
			wire.mu.Unlock()

			if err := ctl.Suspend(t.Context(), ws.ID, "operator", false); err != nil {
				t.Fatalf("request a suspend: %v", err)
			}

			passes(t, ctl, 4)

			start := clock.now()

			// FIFTEEN MINUTES IN HALF-MINUTE STEPS, the hold coming up at its ask where it does.
			for clock.now().Sub(start) < 15*time.Minute {
				if tc.readyAt > 0 && wire.count(nodeapi.CommandWorkspaceSuspend) >= tc.readyAt-1 {
					wire.mu.Lock()
					wire.suspendAborts = false
					wire.mu.Unlock()
				}

				clock.advance(30 * time.Second)
				passes(t, ctl, 4)
			}

			asked := wire.count(nodeapi.CommandWorkspaceSuspend)

			switch {
			case tc.wantAsked != 0 && asked != tc.wantAsked:
				t.Errorf("the host was asked %d suspends, want %d", asked, tc.wantAsked)
			case tc.wantRetried && asked < 3:
				t.Errorf("the host was asked %d suspends, want it asked again, backing off, more than once", asked)
			}

			// PAST ITS BOUND IT IS ASKED NOTHING MORE, however long it waits.
			clock.advance(30 * time.Minute)
			passes(t, ctl, 8)

			if got := wire.count(nodeapi.CommandWorkspaceSuspend); got != asked {
				t.Errorf("past its bound the host was asked %d suspends more", got-asked)
			}

			got := settleTo(t, ctl, ws.ID, a, tc.wantState)
			if got.State != tc.wantState || (tc.wantState == workspace.StateRunning && got.Request !=
				workspace.RequestNone) {
				t.Errorf("the workspace is %s asking %q, want %s", got.State, got.Request, tc.wantState)
			}
		})
	}
}

package app

import (
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// A SUSPENSION ITS NODE REFUSED BECAUSE THE GUEST'S HOLD WAS NOT YET LISTENING IS ASKED AGAIN, BACKING
// OFF, UNTIL ITS BOUND (#2186): a guest whose hold comes up is suspended by a later ask; one whose hold
// never does is asked 5, 10, 20, 40 and then every 60 seconds after each refusal, never past ten minutes
// from its first refusal, and asked nothing more however long it waits; one whose guest comes up to
// refuse it for its coding agent has the agent's one retry, thirty seconds on; a process below the wire
// that names the reason is asked nothing again, as before.
func TestASuspensionRefusedForAGuestNotReadyIsAskedAgainUntilItsBound(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		wire      int
		readyAt   int  // the ask from which the guest answers; 0 is never
		handoff   bool // the guest's first retry, and all after it, refused for its agent
		wantAt    []time.Duration
		wantState workspace.State
	}{
		"the guest answers on the third ask": {readyAt: 3, wantAt: secs(5, 15),
			wantState: workspace.StateSuspended},
		"the guest never answers": {wantAt: secs(5, 15, 35, 75, 135, 195, 255, 315, 375, 435, 495, 555),
			wantState: workspace.StateRunning},
		"the guest comes up to refuse for its agent": {handoff: true, wantAt: secs(5, 35),
			wantState: workspace.StateRunning},
		"refused by a process below the wire": {wire: nodeapi.VersionSuspendGuestNotReady - 1,
			wantState: workspace.StateRunning},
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

			// FIFTEEN MINUTES IN FIVE-SECOND STEPS, noting when each ask after the first was made, the
			// guest coming up at its ask where it does.
			var at []time.Duration

			asked := wire.count(nodeapi.CommandWorkspaceSuspend)
			if asked != 1 {
				t.Fatalf("the host was asked %d suspends before any retry, want 1", asked)
			}

			for clock.now().Sub(start) < 15*time.Minute {
				wire.mu.Lock()
				if tc.readyAt > 0 && asked >= tc.readyAt-1 {
					wire.suspendAborts = false
				}

				if tc.handoff && asked >= 1 {
					wire.suspendAbortedFor = nodeapi.AbortedForAgent
				}
				wire.mu.Unlock()

				clock.advance(5 * time.Second)
				passes(t, ctl, 4)

				if got := wire.count(nodeapi.CommandWorkspaceSuspend); got != asked {
					for range got - asked {
						at = append(at, clock.now().Sub(start))
					}

					asked = got
				}
			}

			if !slices.Equal(at, tc.wantAt) {
				t.Errorf("the host was asked again at %v after the first refusal, want %v", at, tc.wantAt)
			}

			// PAST ITS BOUND, OR ITS LAST WORD, IT IS ASKED NOTHING MORE, however long it waits.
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

// AN OWNER'S NEWER SUSPENSION REFUSED FOR A GUEST NOT READY HAS A BOUND OF ITS OWN (#2186): asked midway
// through an older suspension's retries, while one is held, its refusal begins a chain of its own, still
// asked past the older one's ten minutes, never an inheritor of the older one's bound.
func TestANewerSuspensionRefusedForAGuestNotReadyHasABoundOfItsOwn(t *testing.T) {
	t.Parallel()

	clock := newTestClock()
	ctl, a, wire := controllerOver(t, workspacectl.WithClock(clock.now))
	ws := runningWorkspace(t, ctl, a)

	sealable(t, a)
	atAgentWire(t, a, wire, nodeapi.Version)

	wire.mu.Lock()
	wire.suspendAborts, wire.suspendAbortedFor = true, nodeapi.AbortedForGuest
	wire.mu.Unlock()

	if err := ctl.Suspend(t.Context(), ws.ID, "operator", false); err != nil {
		t.Fatalf("request a suspend: %v", err)
	}

	passes(t, ctl, 4)

	start := clock.now()

	for clock.now().Sub(start) < 5*time.Minute {
		clock.advance(30 * time.Second)
		passes(t, ctl, 4)
	}

	// ITS OWNER ASKS AGAIN, its retry held and not yet asked.
	if err := ctl.Suspend(t.Context(), ws.ID, "owner", false); err != nil {
		t.Fatalf("request the owner's suspend: %v", err)
	}

	passes(t, ctl, 4)

	for clock.now().Sub(start) < 11*time.Minute {
		clock.advance(30 * time.Second)
		passes(t, ctl, 4)
	}

	before := wire.count(nodeapi.CommandWorkspaceSuspend)

	for clock.now().Sub(start) < 14*time.Minute {
		clock.advance(30 * time.Second)
		passes(t, ctl, 4)
	}

	if got := wire.count(nodeapi.CommandWorkspaceSuspend); got <= before {
		t.Errorf("past the older suspension's bound the owner's newer one was asked %d times more, want it "+
			"still asked within its own", got-before)
	}
}

// secs is each of ns seconds as a duration.
func secs(ns ...int) []time.Duration {
	out := make([]time.Duration, 0, len(ns))
	for _, n := range ns {
		out = append(out, time.Duration(n)*time.Second)
	}

	return out
}

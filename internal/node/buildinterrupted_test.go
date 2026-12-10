package node

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/lease"
	"github.com/junioryono/billet/internal/nodeapi"
	"github.com/junioryono/billet/internal/provider"
)

// A GOLDEN BUILD ITS NODE CLOSED IS ANSWERED UNFIT FOR IT (#1487): its provider's notice for the
// build's instance, a workspace compute's and no job's, is recorded and acknowledged rather than
// left as another node's; its next poll answers unfit for the node's reason, asking its guest
// nothing; an instance named for no compute is still another's; and a record whose notices stopped
// is forgotten.
func TestAGoldenBuildItsNodeClosedIsAnsweredUnfitForIt(t *testing.T) {
	t.Parallel()

	for reason, unfit := range map[string]string{
		lease.EgressUnrestoredReason: nodeapi.UnfitEgressUnrestored,
		lease.RootPoolFullReason:     nodeapi.UnfitRootPoolFull,
	} {
		r, host := buildRunner(t)

		clock := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
		r.now = func() time.Time { return clock }

		cmd := aBuild()
		name := provider.InstanceName(cmd.Compute)

		notice := &provider.InterruptionNotice{InstanceID: name, Action: "egress-unrestored", Reason: reason}
		if err := r.handleInterruption(t.Context(), notice); err != nil {
			t.Fatalf("%s: a build's notice = %v, want it taken", reason, err)
		}

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenHeld, cmd, false)
		if !res.OK || res.Workspace == nil || res.Workspace.Hold == nil ||
			res.Workspace.Hold.State != nodeapi.HoldUnfit || res.Workspace.Hold.Reason != unfit {
			t.Errorf("%s: the build's poll answered %+v (%s), want unfit %s", reason, res.Workspace, res.Error, unfit)
		}

		host.mu.Lock()
		asked := len(host.events)
		host.mu.Unlock()

		if asked != 0 {
			t.Errorf("%s: the build's guest was asked %d times, want none", reason, asked)
		}

		// ANOTHER'S STILL: an instance named for no compute.
		other := &provider.InterruptionNotice{InstanceID: "billet-not-a-compute", Reason: reason}
		if err := r.handleInterruption(t.Context(), other); !errors.Is(err, errInterruptionNotOwned) {
			t.Errorf("%s: an instance named for no compute = %v, want another node's", reason, err)
		}

		// FORGOTTEN once its notices stop: a later notice for another compute prunes it.
		clock = clock.Add(interruptedForget + time.Minute)

		later := &provider.InterruptionNotice{InstanceID: provider.InstanceName(strings.Repeat("c", 32)), Reason: reason}
		if err := r.handleInterruption(t.Context(), later); err != nil {
			t.Fatal(err)
		}

		if got := r.interruptedFor(name); got != "" {
			t.Errorf("%s: a build unseen for %s is still recorded %q", reason, interruptedForget+time.Minute, got)
		}
	}
}
